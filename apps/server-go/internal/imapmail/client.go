package imapmail

import (
	"context"
	"crypto/tls"
	"errors"
	"mime"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"
	"github.com/emersion/go-sasl"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

const connectionTimeout = 15 * time.Second

// Dial authenticates over verified TLS. Canceling ctx also interrupts active IMAP commands.
func Dial(ctx context.Context, account store.StoredAccount, options *imapclient.Options) (*imapclient.Client, func(), error) {
	if options == nil {
		options = &imapclient.Options{}
	}
	opts := *options
	if opts.TLSConfig == nil {
		opts.TLSConfig = &tls.Config{}
	} else {
		opts.TLSConfig = opts.TLSConfig.Clone()
	}
	if opts.TLSConfig.ServerName == "" {
		opts.TLSConfig.ServerName = account.IMAP.Host
	}
	opts.TLSConfig.InsecureSkipVerify = false
	opts.WordDecoder = &mime.WordDecoder{CharsetReader: charset.Reader}

	login, cancel := context.WithTimeout(ctx, connectionTimeout)
	defer cancel()
	dialer := opts.Dialer
	if dialer == nil {
		dialer = &net.Dialer{}
	}
	conn, err := dialer.DialContext(login, "tcp", net.JoinHostPort(account.IMAP.Host, strconv.Itoa(account.IMAP.Port)))
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	stopLogin := context.AfterFunc(login, func() { _ = conn.Close() })
	defer stopLogin()
	var client *imapclient.Client
	if account.IMAP.Secure {
		secure := tls.Client(conn, opts.TLSConfig)
		err = secure.HandshakeContext(login)
		if err == nil {
			client = imapclient.New(secure, &opts)
			err = client.WaitGreeting()
		}
	} else {
		client, err = imapclient.NewStartTLS(conn, &opts)
	}
	if err == nil {
		err = authenticate(client, account)
	}
	if err == nil {
		err = login.Err()
	}
	closeSession := func() {
		stop()
		_ = conn.Close()
		if client != nil {
			_ = client.Close()
		}
	}
	if err != nil {
		closeSession()
		return nil, nil, err
	}
	return client, closeSession, nil
}

func authenticate(client *imapclient.Client, account store.StoredAccount) error {
	caps := client.Caps()
	var identified bool
	if caps.Has(imap.CapID) {
		_, err := client.ID(&imap.IDData{Name: "email2api"}).Wait()
		identified = err == nil
	}
	if client.State() != imap.ConnStateAuthenticated {
		var err error
		switch {
		case caps.Has(imap.AuthCap("PLAIN")):
			err = client.Authenticate(sasl.NewPlainClient("", account.Email, account.Password))
		case caps.Has(imap.AuthCap("LOGIN")):
			err = client.Authenticate(imapLogin{username: account.Email, password: account.Password})
		default:
			err = client.Login(account.Email, account.Password).Wait()
		}
		if err != nil {
			return err
		}
	}
	caps = client.Caps()
	if !identified && caps.Has(imap.CapID) {
		_, _ = client.ID(&imap.IDData{Name: "email2api"}).Wait()
	}
	if caps.Has(imap.CapNamespace) {
		_, err := client.Namespace().Wait()
		return err
	}
	return nil
}

type imapLogin struct{ username, password string }

func (auth imapLogin) Start() (string, []byte, error) {
	return sasl.Login, []byte(auth.username), nil
}

func (auth imapLogin) Next(challenge []byte) ([]byte, error) {
	switch strings.ToLower(strings.TrimRight(string(challenge), ":\x00")) {
	case "username", "user name":
		return []byte(auth.username), nil
	case "password":
		return []byte(auth.password), nil
	default:
		return nil, sasl.ErrUnexpectedServerChallenge
	}
}

type Mailbox struct {
	Path               string  `json:"path"`
	Name               string  `json:"name"`
	Depth              int     `json:"depth"`
	Kind               string  `json:"kind"`
	Selectable         bool    `json:"selectable"`
	Available          bool    `json:"available"`
	SelectedMode       *string `json:"selectedMode"`
	CachedMessageCount int     `json:"cachedMessageCount"`
}

func List(client *imapclient.Client) ([]Mailbox, error) {
	options := &imap.ListOptions{ReturnSpecialUse: client.Caps().Has(imap.CapSpecialUse)}
	command := client.List("", "*", options)
	defer command.Close()
	var inbox, junk, fallback *imap.ListData
	var listed []*imap.ListData
	for box := command.Next(); box != nil; box = command.Next() {
		if len(listed) == 10000 {
			return nil, errors.New("IMAP mailbox list too large")
		}
		listed = append(listed, box)
		if !hasAttr(box, imap.MailboxAttrNoSelect) && !hasAttr(box, imap.MailboxAttrNonExistent) {
			switch {
			case inbox == nil && (strings.EqualFold(box.Mailbox, "INBOX") || hasAttr(box, imap.MailboxAttr("\\Inbox"))):
				inbox = box
			case junk == nil && hasAttr(box, imap.MailboxAttrJunk):
				junk = box
			case fallback == nil && (junkName(box.Mailbox) || junkName(mailboxName(box))):
				fallback = box
			}
		}
	}
	if err := command.Close(); err != nil {
		return nil, err
	}
	if junk == nil {
		junk = fallback
	}
	items := make([]Mailbox, 0, len(listed))
	add := func(box *imap.ListData, kind string) {
		depth := 0
		if box.Delim != 0 {
			depth = strings.Count(box.Mailbox, string(box.Delim))
		}
		items = append(items, Mailbox{Path: box.Mailbox, Name: mailboxName(box), Depth: depth,
			Kind: kind, Selectable: kind == "custom", Available: true})
	}
	seen := map[string]bool{}
	if inbox != nil {
		add(inbox, "inbox")
		seen[inbox.Mailbox] = true
	}
	if junk != nil && !seen[junk.Mailbox] {
		add(junk, "junk")
		seen[junk.Mailbox] = true
	}
	for _, box := range listed {
		if seen[box.Mailbox] {
			continue
		}
		special := slices.ContainsFunc(box.Attrs, func(attr imap.MailboxAttr) bool {
			switch strings.ToLower(string(attr)) {
			case "\\noselect", "\\nonexistent", "\\all", "\\archive", "\\drafts", "\\flagged",
				"\\important", "\\inbox", "\\junk", "\\sent", "\\trash":
				return true
			}
			return false
		})
		if !special {
			add(box, "custom")
			seen[box.Mailbox] = true
		}
	}
	return items, nil
}

func hasAttr(box *imap.ListData, attr imap.MailboxAttr) bool {
	return slices.ContainsFunc(box.Attrs, func(a imap.MailboxAttr) bool {
		return strings.EqualFold(string(a), string(attr))
	})
}

func mailboxName(box *imap.ListData) string {
	if box.Delim != 0 {
		delimiter := string(box.Delim)
		if i := strings.LastIndex(box.Mailbox, delimiter); i >= 0 {
			return box.Mailbox[i+len(delimiter):]
		}
	}
	return box.Mailbox
}

func junkName(name string) bool {
	switch strings.ToLower(name) {
	case "junk", "spam", "bulk mail", "垃圾邮件", "垃圾箱", "广告邮件":
		return true
	}
	return false
}

func SupportsIdle(client *imapclient.Client) bool {
	caps := client.Caps()
	return caps.Has(imap.CapIdle) || caps.Has(imap.CapIMAP4rev2)
}
