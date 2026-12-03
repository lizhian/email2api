package imapmail

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

var errIncompleteFetch = errors.New("incomplete IMAP FETCH")

const (
	maxStagedBodyBytes     = 64 << 20
	maxStagedMetadataBytes = 32 << 20
)

type metadata struct {
	uid       imap.UID
	read      bool
	envelope  *imap.Envelope
	date      time.Time
	structure imap.BodyStructure
	headers   []byte
}

type windowMetadata struct {
	window store.MailboxWindow
	rows   []metadata
}

// SyncSelected refreshes one selected mailbox. The caller serializes use of the
// client and provides the current message count and UIDVALIDITY. Cancellation
// closes the selected session to interrupt any in-flight command.
func SyncSelected(ctx context.Context, db *store.Store, client *imapclient.Client, account store.StoredAccount,
	box Mailbox, selected *imap.SelectData, limit int) ([]store.MessageChange, error) {
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	budget := maxStagedMetadataBytes
	metadata, err := readWindow(ctx, db, client, account.ID, box, selected, limit, &budget)
	if err != nil {
		return nil, err
	}
	windows := []store.MailboxWindow{metadata.window}
	if err := db.PlanRetention(ctx, account.ID, windows, false, limit); err != nil {
		return nil, err
	}
	budget = maxStagedBodyBytes
	if err := hydrate(ctx, client, &metadata, &budget); err != nil {
		return nil, err
	}
	if !sameSelection(client, box.Path, selected.NumMessages) {
		return nil, errIncompleteFetch
	}
	return db.SaveMailboxWindows(ctx, account, windows, false)
}

func readWindow(ctx context.Context, db *store.Store, client *imapclient.Client, accountID string,
	box Mailbox, selected *imap.SelectData, limit int, budget *int) (windowMetadata, error) {
	result := windowMetadata{window: store.MailboxWindow{Kind: box.Kind, Path: box.Path}}
	if selected == nil || selected.UIDValidity == 0 || limit < 1 || limit > 10000 {
		return result, errors.New("invalid IMAP window or UIDVALIDITY")
	}
	result.window.Validity = selected.UIDValidity
	if selected.NumMessages == 0 {
		return result, nil
	}
	count := min(selected.NumMessages, uint32(limit))
	start := selected.NumMessages - count + 1
	var sequences imap.SeqSet
	sequences.AddRange(start, selected.NumMessages)
	header := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, HeaderFields: mailcontent.ForwardingHeaders(), Peek: true}
	command := client.Fetch(sequences, &imap.FetchOptions{UID: true, Flags: true, Envelope: true, InternalDate: true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true}, BodySection: []*imap.FetchItemBodySection{header}})
	defer command.Close()
	uids := make(map[imap.UID]bool, count)
	for response := command.Next(); response != nil; response = command.Next() {
		var row metadata
		var hasFlags bool
		var literalErr error
		for item := response.Next(); item != nil; item = response.Next() {
			switch item := item.(type) {
			case imapclient.FetchItemDataUID:
				row.uid = item.UID
			case imapclient.FetchItemDataFlags:
				hasFlags = true
				row.read = slices.ContainsFunc(item.Flags, func(flag imap.Flag) bool {
					return strings.EqualFold(string(flag), string(imap.FlagSeen))
				})
			case imapclient.FetchItemDataEnvelope:
				row.envelope = item.Envelope
			case imapclient.FetchItemDataInternalDate:
				row.date = item.Time
			case imapclient.FetchItemDataBodyStructure:
				row.structure = item.BodyStructure
			case imapclient.FetchItemDataBodySection:
				if item.Section.Specifier == imap.PartSpecifierHeader && len(item.Section.Part) == 0 {
					row.headers, literalErr = readLiteral(item.Literal, 64<<10)
				}
			}
		}
		if literalErr != nil {
			return result, literalErr
		}
		if response.SeqNum < start || response.SeqNum > selected.NumMessages || row.uid == 0 || uids[row.uid] ||
			!hasFlags || row.envelope == nil || row.date.IsZero() || row.structure == nil || row.headers == nil {
			return result, fmt.Errorf("%w: metadata sequence %d, UID %d, flags %t, envelope %t, date %t, structure %t, headers %t",
				errIncompleteFetch, response.SeqNum, row.uid, hasFlags, row.envelope != nil, !row.date.IsZero(), row.structure != nil, row.headers != nil)
		}
		uids[row.uid] = true
		*budget -= 512 + len(row.headers) + len(row.envelope.Subject)
		row.structure.Walk(func(_ []int, part imap.BodyStructure) bool {
			*budget -= 128 + len(part.MediaType())
			return true
		})
		if *budget < 0 {
			// shortcut: bound staged metadata in memory, use disk staging for larger individual syncs.
			return result, errors.New("IMAP sync exceeded its staged metadata limit")
		}
		result.rows = append(result.rows, row)
	}
	if err := command.Close(); err != nil {
		return result, err
	}
	if uint32(len(result.rows)) != count || !sameSelection(client, box.Path, selected.NumMessages) {
		return result, fmt.Errorf("%w: got %d of %d metadata rows or selection changed", errIncompleteFetch, len(result.rows), count)
	}

	versions, err := db.MailboxVersions(ctx, accountID, box.Path, selected.UIDValidity)
	if err != nil {
		return result, err
	}
	for i, row := range result.rows {
		date := row.envelope.Date
		if date.IsZero() {
			date = row.date
		}
		known := versions[uint32(row.uid)]
		displayTime := date.UTC().Format("2006-01-02T15:04:05.000Z")
		if known.HTML == mailcontent.HTMLPolicyVersion && known.DisplayTime != "" {
			displayTime = known.DisplayTime
		}
		message := store.IncomingMessage{UID: uint32(row.uid), Read: row.read, DisplayTime: displayTime}
		if known.HTML != mailcontent.HTMLPolicyVersion {
			message.Content = &mailcontent.Content{}
			message.Headers = row.headers
		} else {
			if known.Attachments != mailcontent.AttachmentMetadataVersion {
				message.Attachments = planBody(row.structure).attachments
			}
			if known.Classification != mailcontent.ClassificationVersion {
				message.Headers = row.headers
			}
			result.rows[i] = metadata{}
		}
		result.window.Messages = append(result.window.Messages, message)
	}
	return result, nil
}

func sameSelection(client *imapclient.Client, path string, count uint32) bool {
	selected := client.Mailbox()
	return selected != nil && selected.Name == path && selected.NumMessages == count
}

func hydrate(ctx context.Context, client *imapclient.Client, metadata *windowMetadata, budget *int) error {
	for i := range metadata.window.Messages {
		message := &metadata.window.Messages[i]
		if message.Omit || message.Content == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		row := metadata.rows[i]
		content, err := fetchContent(client, row, planBody(row.structure))
		if err != nil {
			return fmt.Errorf("fetch UID %d body: %w", row.uid, err)
		}
		size := len(content.Text) + len(content.Preview) + len(content.Subject)
		if content.HTML != nil {
			size += len(*content.HTML)
		}
		*budget -= size
		if *budget < 0 {
			// shortcut: bound staged bodies in memory, use disk staging for larger individual syncs.
			return errors.New("IMAP sync exceeded its staged body limit")
		}
		message.Content = content
	}
	return nil
}

func readLiteral(literal imap.LiteralReader, limit int) ([]byte, error) {
	if literal == nil {
		return nil, errIncompleteFetch
	}
	if literal.Size() > int64(limit) {
		return nil, fmt.Errorf("IMAP literal exceeds %d bytes", limit)
	}
	data, err := io.ReadAll(literal)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != literal.Size() {
		return nil, errIncompleteFetch
	}
	return data, nil
}
