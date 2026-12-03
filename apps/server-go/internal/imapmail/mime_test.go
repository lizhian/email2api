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
)

func TestFetchContentPreservesLongTextAndHTML(t *testing.T) {
	text := strings.Repeat("abcde", 1<<18) + " plain tail"
	html := "<p>" + strings.Repeat("fghij", 1<<18) + " html tail</p>"
	encoded := base64.StdEncoding.EncodeToString([]byte(text))
	structure := &imap.BodyStructureMultiPart{Subtype: "alternative", Children: []imap.BodyStructure{
		&imap.BodyStructureSinglePart{Type: "text", Subtype: "plain", Encoding: "base64", Size: uint32(len(encoded))},
		&imap.BodyStructureSinglePart{Type: "text", Subtype: "html", Encoding: "8bit", Size: uint32(len(html))},
	}}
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
		if command != "UID FETCH 42 (UID BODY.PEEK[1] BODY.PEEK[2])" {
			serverErr <- fmt.Errorf("unexpected body command %q", command)
			return
		}
		_, err = fmt.Fprintf(server, "* 1 FETCH (UID 42 BODY[2] {%d}\r\n%s BODY[1] {%d}\r\n%s)\r\n%s OK complete\r\n", len(html), html, len(encoded), encoded, tag)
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
	if content.Text != text || content.HTML == nil || *content.HTML != html || content.Preview != text[:180] {
		t.Fatalf("body changed, text bytes: %d, HTML present: %t, preview bytes: %d", len(content.Text), content.HTML != nil, len(content.Preview))
	}
}

func TestFetchContentRejectsOversizedTextBeforeFetch(t *testing.T) {
	structure := &imap.BodyStructureSinglePart{Type: "text", Subtype: "plain", Size: maxMessageTextBytes + 1}
	if content, err := fetchContent(nil, metadata{}, planBody(structure)); content != nil || !errors.Is(err, errBodySize) {
		t.Fatalf("oversized body returned content=%t, error=%v", content != nil, err)
	}
}
