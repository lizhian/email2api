package imapmail

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

var errIncompleteFetch = errors.New("incomplete IMAP FETCH")

const maxStagedMetadataBytes = 32 << 20

type metadata struct {
	uid                         imap.UID
	read                        bool
	envelope                    *imap.Envelope
	date                        time.Time
	headers                     []byte
	needsBody, needsAttachments bool
}

type windowMetadata struct {
	window store.MailboxWindow
	rows   []metadata
}

// SyncSelected refreshes one selected mailbox. The caller serializes use of the
// client and provides the current message count and UIDVALIDITY. Cancellation
// closes the selected session to interrupt any in-flight command.
func SyncSelected(ctx context.Context, db *store.Store, client *imapclient.Client, options *imapclient.Options,
	account store.StoredAccount, box Mailbox, selected *imap.SelectData, limit int) ([]store.MessageChange, int, error) {
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	budget := maxStagedMetadataBytes
	metadata, err := readWindow(ctx, db, client, account.ID, box, selected, limit, &budget)
	if err != nil {
		return nil, 0, err
	}
	defer metadata.window.CloseStagedBodies()
	if err := db.PlanRetention(ctx, account.ID, metadata.window, limit); err != nil {
		return nil, 0, err
	}
	failed, err := hydrate(ctx, db, client, options, account, &metadata)
	if err != nil {
		return nil, 0, err
	}
	if !sameSelection(client, box.Path, selected.NumMessages) {
		return nil, 0, errIncompleteFetch
	}
	metadata.window.Partial = failed > 0
	changes, err := db.SaveMailboxWindow(ctx, account, metadata.window)
	return changes, failed, err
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
		BodySection: []*imap.FetchItemBodySection{header}})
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
			!hasFlags || row.envelope == nil || row.date.IsZero() || row.headers == nil {
			return result, fmt.Errorf("%w: metadata sequence %d, UID %d, flags %t, envelope %t, date %t, headers %t",
				errIncompleteFetch, response.SeqNum, row.uid, hasFlags, row.envelope != nil, !row.date.IsZero(), row.headers != nil)
		}
		uids[row.uid] = true
		*budget -= 512 + len(row.headers) + len(row.envelope.Subject)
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
	for i := range result.rows {
		row := &result.rows[i]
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
		row.needsBody = known.HTML != mailcontent.HTMLPolicyVersion || known.CorruptBody
		row.needsAttachments = known.Attachments != mailcontent.AttachmentMetadataVersion
		if row.needsBody || known.Classification != mailcontent.ClassificationVersion {
			message.Headers = row.headers
		}
		result.window.Messages = append(result.window.Messages, message)
	}
	return result, nil
}

func sameSelection(client *imapclient.Client, path string, count uint32) bool {
	selected := client.Mailbox()
	return selected != nil && selected.Name == path && selected.NumMessages == count
}

func hydrate(ctx context.Context, db *store.Store, client *imapclient.Client, options *imapclient.Options,
	account store.StoredAccount, metadata *windowMetadata) (int, error) {
	// A malformed BODYSTRUCTURE can close its connection. Keep the verified
	// metadata window and IDLE session on a separate connection.
	var bodies *imapclient.Client
	closeBodies := func() {}
	defer func() { closeBodies() }()
	openBodies := func() error {
		if bodies != nil {
			return nil
		}
		var err error
		bodies, closeBodies, err = Dial(ctx, account, options)
		if err != nil {
			closeBodies = func() {}
			return err
		}
		selection, err := bodies.Select(metadata.window.Path, &imap.SelectOptions{ReadOnly: true}).Wait()
		if err == nil && selection.UIDValidity != metadata.window.Validity {
			return errors.New("IMAP UIDVALIDITY changed during body fetch")
		}
		return err
	}
	failed := 0
	for i := range metadata.window.Messages {
		message := &metadata.window.Messages[i]
		row := metadata.rows[i]
		if message.Omit || (!row.needsBody && !row.needsAttachments) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := openBodies(); err != nil {
			return 0, err
		}
		structure, structureErr := fetchStructure(bodies, row.uid)
		var content *mailcontent.Content
		var err error
		if structureErr != nil {
			closeBodies()
			bodies = nil
			if err := openBodies(); err != nil {
				return 0, err
			}
			content, err = fetchOriginal(bodies, row)
			if err != nil {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				closeBodies()
				bodies = nil
				failed++
				slog.Debug("IMAP message skipped after raw MIME fallback", "folderKind", metadata.window.Kind,
					"uidValidity", metadata.window.Validity, "uid", row.uid)
				// Keep the UID in the verified window so the cache retains any existing copy.
				message.Headers = nil
				continue
			}
		} else {
			plan := planBody(structure)
			if !row.needsBody {
				message.Attachments = plan.attachments
				continue
			}
			content, err = fetchContent(client, row, plan)
			if err != nil {
				return 0, fmt.Errorf("fetch UID %d body: %w", row.uid, err)
			}
		}
		if !row.needsBody {
			message.Attachments = content.Attachments
			continue
		}
		if err := db.StageMailboxBody(&metadata.window, i, content); err != nil {
			return 0, fmt.Errorf("stage UID %d body: %w", row.uid, err)
		}
	}
	return failed, nil
}

func fetchStructure(client *imapclient.Client, uid imap.UID) (imap.BodyStructure, error) {
	command := client.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true}})
	defer command.Close()
	var got imap.UID
	var structure imap.BodyStructure
	if response := command.Next(); response != nil {
		for item := response.Next(); item != nil; item = response.Next() {
			switch item := item.(type) {
			case imapclient.FetchItemDataUID:
				got = item.UID
			case imapclient.FetchItemDataBodyStructure:
				structure = item.BodyStructure
			}
		}
	}
	extra := command.Next() != nil
	if err := command.Close(); err != nil {
		return nil, err
	}
	if extra || got != uid || structure == nil {
		return nil, errIncompleteFetch
	}
	return structure, nil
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
