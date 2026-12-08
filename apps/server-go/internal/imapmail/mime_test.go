package imapmail

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
)

// GB18030 encoding of the paragraph followed by <script>bad()</script>.
const exmailHTMLBase64 = "PHA+xvPStc6i0MXTys/ktcfCvMzh0NE8L3A+PHNjcmlwdD5iYWQoKTwvc2NyaXB0Pg=="
const exmailText = "企业微信邮箱登录提醒"

func TestFetchContentPreservesLongTextAndHTML(t *testing.T) {
	text := strings.Repeat("abcde", 1<<18) + " plain tail"
	html := "<p>" + strings.Repeat("fghij", 1<<18) + " html tail</p>"
	encoded := base64.StdEncoding.EncodeToString([]byte(text))
	structure := &imap.BodyStructureMultiPart{Subtype: "alternative", Children: []imap.BodyStructure{
		&imap.BodyStructureSinglePart{Type: "text", Subtype: "plain", Encoding: "base64", Size: uint32(len(encoded))},
		&imap.BodyStructureSinglePart{Type: "text", Subtype: "html", Encoding: "8bit", Size: uint32(len(html))},
	}}
	content := fetchFixtureContent(t, structure, func(command string) string {
		if command != "UID FETCH 42 (UID BODY.PEEK[1] BODY.PEEK[2])" {
			t.Errorf("unexpected body command %q", command)
		}
		return fmt.Sprintf("BODY[2] {%d}\r\n%s BODY[1] {%d}\r\n%s", len(html), html, len(encoded), encoded)
	})
	if content.Text != text || content.HTML == nil || *content.HTML != html || content.Preview != text[:180] {
		t.Fatalf("body changed, text bytes: %d, HTML present: %t, preview bytes: %d", len(content.Text), content.HTML != nil, len(content.Preview))
	}
}

func TestFetchContentGB18030HTML(t *testing.T) {
	for _, test := range []struct {
		name, section, literal string
		corrupt                bool
	}{
		{name: "SinglePart", section: "TEXT", literal: exmailHTMLBase64 + "\r\n\r\n"},
		{name: "TrailingNUL", section: "1", literal: exmailHTMLBase64 + "\r\n\x00"},
		{name: "EmbeddedNUL", section: "1", literal: exmailHTMLBase64[:4] + "\x00" + exmailHTMLBase64[4:], corrupt: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			part := &imap.BodyStructureSinglePart{Type: "text", Subtype: "html", Encoding: "BASE64",
				Params: map[string]string{"charset": "gb18030"}, Size: uint32(len(test.literal))}
			var structure imap.BodyStructure = part
			if test.section != "TEXT" {
				structure = &imap.BodyStructureMultiPart{Subtype: "mixed", Children: []imap.BodyStructure{part}}
			}
			content := fetchFixtureContent(t, structure, func(command string) string {
				section, literal := test.section, test.literal
				want := "UID FETCH 42 (UID BODY.PEEK[" + section + "])"
				if command != want {
					t.Errorf("body command = %q, want %q", command, want)
				}
				if test.section == "TEXT" && command == "UID FETCH 42 (UID BODY.PEEK[1])" {
					section, literal = "1", exmailHTMLBase64+"\r\n\x00"
				}
				return fmt.Sprintf("BODY[%s] {%d}\r\n%s", section, len(literal), literal)
			})
			if test.corrupt {
				if !strings.Contains(content.Text, exmailHTMLBase64[4:]) || strings.Contains(content.Text, exmailText) {
					t.Fatalf("expected raw base64 fallback for embedded NUL, got %q", content.Text)
				}
				if strings.Contains(content.Text, "\x00") || content.HTML == nil || strings.Contains(*content.HTML, "\x00") {
					t.Fatalf("expected NUL-free fallback text and HTML, got text %q, HTML %v", content.Text, content.HTML)
				}
				return
			}
			if content.Text != exmailText || content.HTML == nil || *content.HTML != "<p>"+exmailText+"</p>" {
				t.Fatalf("expected decoded and sanitized HTML text %q, got text %q", exmailText, content.Text)
			}
		})
	}
}

func TestParseOriginalSinglePartGB18030HTML(t *testing.T) {
	original := "Content-Type: text/html; charset=gb18030\r\nContent-Transfer-Encoding: base64\r\n\r\n" + exmailHTMLBase64 + "\r\n"
	content, err := parseOriginal(metadata{envelope: &imap.Envelope{}}, []byte(original))
	if err != nil {
		t.Fatal(err)
	}
	if content.Text != exmailText || content.HTML == nil || *content.HTML != "<p>"+exmailText+"</p>" {
		t.Fatalf("expected decoded and sanitized original HTML, got text %q", content.Text)
	}
}

func fetchFixtureContent(t *testing.T, structure imap.BodyStructure, body func(command string) string) *mailcontent.Content {
	t.Helper()
	conn, server := net.Pipe()
	defer conn.Close()
	defer server.Close()
	if err := server.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	serverErr := make(chan error, 1)
	go func() {
		defer server.Close()
		if _, err := io.WriteString(server, "* PREAUTH [CAPABILITY IMAP4rev1] fixture\r\n"); err != nil {
			serverErr <- err
			return
		}
		line, err := bufio.NewReader(server).ReadString('\n')
		if err != nil {
			serverErr <- err
			return
		}
		tag, command, _ := strings.Cut(strings.TrimSpace(line), " ")
		_, err = fmt.Fprintf(server, "* 1 FETCH (UID 42 %s)\r\n%s OK complete\r\n", body(command), tag)
		serverErr <- err
	}()
	client := imapclient.New(conn, nil)
	defer client.Close()
	if err := client.WaitGreeting(); err != nil {
		t.Fatal(err)
	}
	content, err := fetchContent(client, metadata{uid: 42, envelope: &imap.Envelope{}}, planBody(structure))
	if fixtureErr := <-serverErr; fixtureErr != nil {
		t.Fatal(fixtureErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func TestFetchContentRejectsOversizedTextBeforeFetch(t *testing.T) {
	structure := &imap.BodyStructureSinglePart{Type: "text", Subtype: "plain", Size: maxMessageTextBytes + 1}
	if content, err := fetchContent(nil, metadata{}, planBody(structure)); content != nil || !errors.Is(err, errBodySize) {
		t.Fatalf("oversized body returned content=%t, error=%v", content != nil, err)
	}
}
