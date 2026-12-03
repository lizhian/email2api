package mailcontent

import (
	"bufio"
	"bytes"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
	"golang.org/x/net/html"
)

const ClassificationVersion = 3

type Address struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

type Classification struct {
	ClassificationVersion int      `json:"classificationVersion"`
	Labels                []string `json:"labels"`
	VerificationCode      *string  `json:"verificationCode"`
	UnsubscribeURL        *string  `json:"unsubscribeUrl"`
	ForwardedVia          *string  `json:"forwardedVia"`
	ForwardedViaSource    *string  `json:"forwardedViaSource"`
}

type ClassificationInput struct {
	To, CC []Address
	Text   string
	HTML   *string
}

type Forwarding struct {
	Address, Source string
}

var forwardingTiers = []struct {
	fields []string
	source string
}{
	{[]string{"Resent-Sender"}, "resent"},
	{[]string{"Resent-From"}, "resent"},
	{[]string{"X-Forwarded-For"}, "forwarded-header"},
	{[]string{"Delivered-To", "X-Original-To", "Original-Recipient", "X-Original-Recipient", "Envelope-To", "X-Envelope-To"}, "delivery-chain"},
}

func ForwardingHeaders() []string {
	var names []string
	for _, tier := range forwardingTiers {
		names = append(names, tier.fields...)
	}
	return append(names, "To", "Cc")
}

func Classify(email string, aliases []string, input ClassificationInput, headers []byte, preserved Forwarding) Classification {
	local := map[string]bool{normalizeAddress(email): true}
	for _, alias := range aliases {
		local[normalizeAddress(alias)] = true
	}
	var recipients []string
	direct := false
	for _, list := range [][]Address{input.To, input.CC} {
		for _, address := range list {
			recipients = append(recipients, address.Address)
			direct = direct || local[normalizeAddress(address.Address)]
		}
	}
	via := preserved
	if headers != nil {
		via = headerForwarding(headers, local)
	}
	if via.Source == "" && !direct {
		if candidates := uniqueRecipients(recipients, local); len(candidates) == 1 {
			via = Forwarding{candidates[0], "recipient"}
		}
	}
	result := Classification{ClassificationVersion: ClassificationVersion, Labels: []string{}}
	if via.Address != "" && !local[normalizeAddress(via.Address)] {
		result.ForwardedVia, result.ForwardedViaSource = &via.Address, &via.Source
	}
	if !direct || result.ForwardedVia != nil {
		result.Labels = append(result.Labels, "forwarded")
	}
	if result.VerificationCode = verificationCode(input.Text); result.VerificationCode != nil {
		result.Labels = append(result.Labels, "verification_code")
	}
	if result.UnsubscribeURL = unsubscribeURL(input.HTML); result.UnsubscribeURL != nil {
		result.Labels = append(result.Labels, "unsubscribe")
	}
	return result
}

func headerForwarding(raw []byte, local map[string]bool) Forwarding {
	h, err := textproto.ReadHeader(bufio.NewReader(io.MultiReader(bytes.NewReader(raw), strings.NewReader("\r\n\r\n"))))
	if err != nil {
		return Forwarding{}
	}
	for _, tier := range forwardingTiers {
		for fields := h.Fields(); fields.Next(); {
			if !slices.ContainsFunc(tier.fields, func(name string) bool { return strings.EqualFold(name, fields.Key()) }) {
				continue
			}
			value := fields.Value()
			addrs, _ := mail.ParseAddressList(value)
			if len(addrs) == 0 {
				// Delivery status headers may use the RFC 3464 "rfc822; address" form.
				if prefix, rest, ok := strings.Cut(value, ";"); ok && strings.EqualFold(strings.TrimSpace(prefix), "rfc822") {
					addrs, _ = mail.ParseAddressList(rest)
				}
			}
			var addresses []string
			for _, address := range addrs {
				addresses = append(addresses, address.Address)
			}
			switch candidates := uniqueRecipients(addresses, local); len(candidates) {
			case 0:
				continue
			case 1:
				return Forwarding{candidates[0], tier.source}
			default:
				return Forwarding{Source: "conflict"}
			}
		}
	}
	return Forwarding{}
}

func normalizeAddress(address string) string {
	return strings.ToLower(strings.TrimSpace(address))
}

var emailAddress = regexp.MustCompile(`^[^\s@]+@[^\s@]+$`)

func uniqueRecipients(values []string, local map[string]bool) []string {
	var result []string
	for _, value := range values {
		value = normalizeAddress(value)
		if !local[value] && emailAddress.MatchString(value) && !slices.Contains(result, value) {
			result = append(result, value)
		}
	}
	return result
}

var (
	codeKeyword  = regexp.MustCompile(`(?i)验证码|校验码|动态码|一次性密码|\botp\b|verification\s+code|security\s+code|auth(?:entication|orization)?\s+code|\bcode\b`)
	alphanumeric = regexp.MustCompile(`[A-Za-z0-9]+`)
	unsubscribe  = regexp.MustCompile(`(?i)取消订阅|退订|unsubscribe`)
)

func verificationCode(value string) *string {
	text := strings.Join(strings.Fields(value), " ")
	for _, keyword := range codeKeyword.FindAllStringIndex(text, -1) {
		end := keyword[1]
		for i := 0; i < 48 && end < len(text); i++ {
			_, size := utf8.DecodeRuneInString(text[end:])
			end += size
		}
		if code := nearestCode(text[keyword[1]:end], false); code != nil {
			return code
		}
		start := keyword[0]
		for i := 0; i < 48 && start > 0; i++ {
			_, size := utf8.DecodeLastRuneInString(text[:start])
			start -= size
		}
		if code := nearestCode(text[start:keyword[0]], true); code != nil {
			return code
		}
	}
	return nil
}

func nearestCode(text string, reverse bool) *string {
	words := alphanumeric.FindAllString(text, -1)
	if reverse {
		slices.Reverse(words)
	}
	for _, word := range words {
		if len(word) >= 4 && len(word) <= 8 && strings.ContainsAny(word, "0123456789") {
			return &word
		}
	}
	return nil
}

func unsubscribeURL(value *string) *string {
	if value == nil || !unsubscribe.MatchString(*value) {
		return nil
	}
	doc, err := html.Parse(strings.NewReader(*value))
	if err != nil {
		return nil
	}
	contexts := make(map[*html.Node]bool)
	for node := range doc.Descendants() {
		if node.Type != html.ElementNode || node.Data != "a" {
			continue
		}
		for _, attr := range node.Attr {
			if attr.Key == "data-safe-href" {
				matches, checked := contexts[node.Parent]
				if !checked {
					matches = unsubscribe.MatchString(HTMLText(node.Parent))
					contexts[node.Parent] = matches
				}
				if link := safeURL(attr.Val, false); link != "" && matches {
					return &link
				}
			}
		}
	}
	return nil
}

func HTMLText(node *html.Node) string {
	var text strings.Builder
	for child := range node.Descendants() {
		if child.Type == html.TextNode && child.Parent.Data != "style" {
			text.WriteString(child.Data)
		}
	}
	return text.String()
}
