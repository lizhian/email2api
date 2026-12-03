package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

var (
	ErrCursor          = errors.New("分页游标无效")
	ErrMessageNotFound = errors.New("邮件不存在")
)

type MessageQuery struct {
	AccountID, View, After, Before, Cursor string
	Filters                                []string
	Limit                                  int
}

type MessagePage struct {
	Items      []MessageSummary `json:"items"`
	NextCursor *string          `json:"nextCursor"`
	Total      int              `json:"total"`
}

type MessageSummary struct {
	ID             string          `json:"id"`
	AccountID      string          `json:"accountId"`
	AccountEmail   string          `json:"accountEmail"`
	Subject        string          `json:"subject"`
	From           json.RawMessage `json:"from"`
	Preview        string          `json:"preview"`
	DisplayTime    string          `json:"displayTime"`
	Folder         string          `json:"folder"`
	Read           bool            `json:"read"`
	HasAttachments bool            `json:"hasAttachments"`
	Labels         []string        `json:"labels"`
	ForwardedVia   *string         `json:"forwardedVia"`
}

type messageContent struct {
	Subject      string          `json:"subject"`
	From         json.RawMessage `json:"from"`
	Preview      string          `json:"preview"`
	Labels       []string        `json:"labels"`
	ForwardedVia *string         `json:"forwardedVia"`
}

type MessageDetail struct {
	MessageSummary
	To               json.RawMessage     `json:"to"`
	CC               json.RawMessage     `json:"cc"`
	Attachments      []MessageAttachment `json:"attachments"`
	Text             string              `json:"text"`
	HTML             *string             `json:"html"`
	VerificationCode *string             `json:"verificationCode"`
	UnsubscribeURL   *string             `json:"unsubscribeUrl"`
}

type MessageAttachment struct {
	ID          *string         `json:"id"`
	Filename    string          `json:"filename"`
	ContentType string          `json:"contentType"`
	Size        json.RawMessage `json:"size,omitempty"`
}

func (s *Store) GetMessage(ctx context.Context, id string) (MessageDetail, error) {
	row, err := readMessage(s.db.QueryRowContext(ctx, messageSelect+" WHERE messages.id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return MessageDetail{}, ErrMessageNotFound
	}
	if err != nil {
		return MessageDetail{}, err
	}
	email, err := s.accountEmail(row.config)
	if err != nil {
		return MessageDetail{}, err
	}
	var content struct {
		messageContent
		To               json.RawMessage   `json:"to"`
		CC               json.RawMessage   `json:"cc"`
		Attachments      []json.RawMessage `json:"attachments"`
		Text             string            `json:"text"`
		HTML             *string           `json:"html"`
		VerificationCode *string           `json:"verificationCode"`
		UnsubscribeURL   *string           `json:"unsubscribeUrl"`
	}
	if err := s.crypto.decrypt(row.content, &content); err != nil {
		return MessageDetail{}, err
	}
	if row.config == nil || content.Attachments == nil {
		return MessageDetail{}, errors.New("incomplete cached message")
	}
	attachments := make([]MessageAttachment, 0, len(content.Attachments))
	for _, value := range content.Attachments {
		attachment, err := publicAttachment(value)
		if err != nil {
			return MessageDetail{}, err
		}
		attachments = append(attachments, attachment)
	}
	return MessageDetail{
		MessageSummary: row.summary(content.messageContent, email),
		To:             content.To, CC: content.CC, Attachments: attachments, Text: content.Text, HTML: content.HTML,
		VerificationCode: content.VerificationCode, UnsubscribeURL: content.UnsubscribeURL,
	}, nil
}

func publicAttachment(value json.RawMessage) (MessageAttachment, error) {
	fallback := MessageAttachment{Filename: "附件", ContentType: "application/octet-stream", Size: json.RawMessage("null")}
	var name *string
	if json.Unmarshal(value, &name) == nil && name != nil {
		fallback.Filename = *name
		return fallback, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(value, &fields); err != nil || fields == nil {
		return MessageAttachment{}, errors.New("invalid cached attachment")
	}
	fieldString := func(key string) *string {
		var value *string
		if json.Unmarshal(fields[key], &value) != nil {
			return nil
		}
		return value
	}
	id, part, filename, contentType := fieldString("id"), fieldString("part"), fieldString("filename"), fieldString("contentType")
	if id != nil && part != nil && filename != nil && contentType != nil {
		return MessageAttachment{ID: id, Filename: *filename, ContentType: *contentType, Size: fields["size"]}, nil
	}
	var legacyName any
	if json.Unmarshal(fields["filename"], &legacyName) == nil && legacyName != nil {
		fallback.Filename = fmt.Sprint(legacyName)
	}
	return fallback, nil
}

func (s *Store) ListMessages(ctx context.Context, query MessageQuery) (MessagePage, error) {
	page := MessagePage{Items: make([]MessageSummary, 0, query.Limit)}
	cursor, err := parseCursor(query.Cursor)
	if err != nil {
		return page, err
	}
	conditions := []string{"1"}
	var args []any
	if query.AccountID != "" {
		conditions = append(conditions, "account_id = ?")
		args = append(args, query.AccountID)
	}
	switch query.View {
	case "unread":
		conditions = append(conditions, "is_read = 0")
	case "junk":
		conditions = append(conditions, "folder_kind = 'junk'")
	}
	if query.After != "" {
		conditions = append(conditions, "display_time >= ?")
		args = append(args, query.After)
	}
	if query.Before != "" {
		conditions = append(conditions, "display_time < ?")
		args = append(args, query.Before)
	}
	var labelFilters []string
	for _, filter := range query.Filters {
		if filter == "attachment" {
			conditions = append(conditions, "has_attachments = 1")
		} else {
			labelFilters = append(labelFilters, filter)
		}
	}
	where := " WHERE " + strings.Join(conditions, " AND ")

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer tx.Rollback()

	statement := messageSelect + where
	const order = " ORDER BY display_time DESC, messages.id DESC"
	filterLabels := len(labelFilters) != 0
	if !filterLabels {
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages"+where, args...).Scan(&page.Total); err != nil {
			return page, err
		}
		if cursor != nil {
			statement += " AND (display_time, messages.id) < (?, ?)"
			args = append(args, cursor[0], cursor[1])
		}
		statement += order + " LIMIT ?"
		args = append(args, query.Limit+1)
	} else {
		// Encrypted labels require checking every candidate to count matches before the cursor.
		statement += order
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()

	emails := make(map[string]string)
	for rows.Next() {
		row, err := readMessage(rows)
		if err != nil {
			return page, err
		}
		var content messageContent
		if filterLabels {
			if err := s.crypto.decrypt(row.content, &content); err != nil {
				return page, err
			}
			if !hasLabels(content.Labels, labelFilters) {
				continue
			}
			page.Total++
			if cursor != nil && (row.DisplayTime > cursor[0] ||
				(row.DisplayTime == cursor[0] && row.ID >= cursor[1])) {
				continue
			}
		}
		if len(page.Items) == query.Limit {
			if page.NextCursor == nil {
				tail := page.Items[len(page.Items)-1]
				page.NextCursor = new(encodeCursor(tail.DisplayTime, tail.ID))
			}
			if !filterLabels {
				break
			}
			continue
		}
		if !filterLabels {
			if err := s.crypto.decrypt(row.content, &content); err != nil {
				return page, err
			}
		}
		email, ok := emails[row.AccountID]
		if !ok {
			email, err = s.accountEmail(row.config)
			if err != nil {
				return page, err
			}
			emails[row.AccountID] = email
		}
		page.Items = append(page.Items, row.summary(content, email))
	}
	return page, rows.Err()
}

const messageSelect = `SELECT messages.id, account_id, display_time, folder_kind, is_read, has_attachments,
	content_enc, config_enc FROM messages LEFT JOIN accounts ON accounts.id = messages.account_id`

type messageRow struct {
	MessageSummary
	content, config []byte
}

func readMessage(scanner interface{ Scan(...any) error }) (messageRow, error) {
	var row messageRow
	var read, hasAttachments int
	err := scanner.Scan(&row.ID, &row.AccountID, &row.DisplayTime, &row.Folder, &read, &hasAttachments, &row.content, &row.config)
	row.Read, row.HasAttachments = read != 0, hasAttachments != 0
	return row, err
}

func (s *Store) accountEmail(config []byte) (string, error) {
	if config == nil {
		return "", nil
	}
	var account struct {
		Email string `json:"email"`
	}
	err := s.crypto.decrypt(config, &account)
	return account.Email, err
}

func (row messageRow) summary(content messageContent, email string) MessageSummary {
	summary := row.MessageSummary
	summary.AccountEmail = email
	summary.Subject, summary.From, summary.Preview = content.Subject, content.From, content.Preview
	summary.Labels, summary.ForwardedVia = content.Labels, content.ForwardedVia
	if summary.Labels == nil {
		summary.Labels = []string{}
	}
	return summary
}

func hasLabels(labels, filters []string) bool {
	for _, filter := range filters {
		if !slices.Contains(labels, filter) {
			return false
		}
	}
	return true
}

func parseCursor(encoded string) ([]string, error) {
	if encoded == "" {
		return nil, nil
	}
	// Node accepts either Base64 alphabet, ignoring non-alphabet characters and trailing padding.
	prefix, _, _ := strings.Cut(encoded, "=")
	normalized := strings.Map(func(r rune) rune {
		switch {
		case r == '+':
			return '-'
		case r == '/':
			return '_'
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return -1
		}
	}, prefix)
	if len(normalized)%4 == 1 {
		normalized = normalized[:len(normalized)-1]
	}
	data, err := base64.RawURLEncoding.DecodeString(normalized)
	if err != nil {
		return nil, ErrCursor
	}
	var parts []*string
	if json.Unmarshal(data, &parts) != nil || len(parts) != 2 || parts[0] == nil || parts[1] == nil {
		return nil, ErrCursor
	}
	return []string{*parts[0], *parts[1]}, nil
}

func encodeCursor(time, id string) string {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode([2]string{time, id})
	return base64.RawURLEncoding.EncodeToString(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
}
