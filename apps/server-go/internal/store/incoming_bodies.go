package store

import (
	"io"
	"os"

	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
)

type mailboxBodies struct {
	file *os.File
	path string
}

// StageMailboxBody keeps completed FETCH results out of memory until the entire window can be committed.
func (s *Store) StageMailboxBody(window *MailboxWindow, index int, content *mailcontent.Content) error {
	if window.bodies == nil {
		file, err := os.CreateTemp("", "email2api-bodies-*")
		if err != nil {
			return err
		}
		window.bodies = &mailboxBodies{file: file}
		// Unlink now where supported so a process crash leaves no temp file.
		if err := os.Remove(file.Name()); err != nil {
			window.bodies.path = file.Name()
		}
	}
	sealed, err := s.crypto.encrypt(content)
	if err != nil {
		return err
	}
	offset, err := window.bodies.file.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if _, err := window.bodies.file.Write(sealed); err != nil {
		return err
	}
	message := &window.Messages[index]
	message.Content, message.bodyOffset, message.bodySize = nil, offset, len(sealed)
	return nil
}

func (s *Store) readMailboxBody(bodies *mailboxBodies, message IncomingMessage) (*mailcontent.Content, error) {
	sealed := make([]byte, message.bodySize)
	if _, err := bodies.file.ReadAt(sealed, message.bodyOffset); err != nil {
		return nil, err
	}
	var content mailcontent.Content
	if err := s.crypto.decrypt(sealed, &content); err != nil {
		return nil, err
	}
	return &content, nil
}

func (w *MailboxWindow) CloseStagedBodies() {
	if w.bodies == nil {
		return
	}
	_ = w.bodies.file.Close()
	if w.bodies.path != "" {
		_ = os.Remove(w.bodies.path)
	}
}
