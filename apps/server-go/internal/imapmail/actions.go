package imapmail

import (
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

var ErrStaleMailbox = errors.New("IMAP mailbox UIDVALIDITY changed")

func SelectMessageMailbox(client *imapclient.Client, location store.MessageLocation, readOnly bool) error {
	selected, err := client.Select(location.Path, &imap.SelectOptions{ReadOnly: readOnly}).Wait()
	if err != nil {
		return err
	}
	if selected.UIDValidity == 0 || strconv.FormatUint(uint64(selected.UIDValidity), 10) != location.Validity || location.UID == 0 {
		return ErrStaleMailbox
	}
	return nil
}

func StoreSeen(client *imapclient.Client, locations []store.MessageLocation, read bool) ([]store.MessageLocation, error) {
	var uids imap.UIDSet
	for _, location := range locations {
		if location.UID == 0 {
			return nil, ErrStaleMailbox
		}
		uids.AddNum(imap.UID(location.UID))
	}
	op := imap.StoreFlagsAdd
	if !read {
		op = imap.StoreFlagsDel
	}
	command := client.Store(uids, &imap.StoreFlags{Op: op, Flags: []imap.Flag{imap.FlagSeen}}, nil)
	confirmed := make(map[imap.UID]bool, len(locations))
	for response := command.Next(); response != nil; response = command.Next() {
		var uid imap.UID
		var flags *imapclient.FetchItemDataFlags
		for item := response.Next(); item != nil; item = response.Next() {
			switch value := item.(type) {
			case imapclient.FetchItemDataUID:
				uid = value.UID
			case imapclient.FetchItemDataFlags:
				flags = &value
			}
		}
		if flags != nil {
			seen := slices.ContainsFunc(flags.Flags, func(flag imap.Flag) bool {
				return strings.EqualFold(string(flag), string(imap.FlagSeen))
			})
			confirmed[uid] = seen == read
		}
	}
	if err := command.Close(); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(locations), func(location store.MessageLocation) bool {
		return !confirmed[imap.UID(location.UID)]
	}), nil
}
