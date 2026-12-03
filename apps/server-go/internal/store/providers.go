package store

import (
	"strings"

	"github.com/lizhian/email2api/apps/server-go/internal/jsstring"
)

type MailServer struct {
	Host   string `json:"host"`
	Port   int    `json:"port"`
	Secure bool   `json:"secure"`
}

type IMAPConfig struct {
	Provider string `json:"provider"`
	MailServer
}

type MailServerInput struct {
	Host   string `json:"host"`
	Port   *int   `json:"port"`
	Secure *bool  `json:"secure"`
}

type IMAPInput struct {
	Provider string
	MailServerInput
}

var providers = map[string]struct {
	imapHost string
	smtp     MailServer
}{
	"qq":            {"imap.qq.com", MailServer{"smtp.qq.com", 465, true}},
	"gmail":         {"imap.gmail.com", MailServer{"smtp.gmail.com", 465, true}},
	"icloud":        {"imap.mail.me.com", MailServer{"smtp.mail.me.com", 587, false}},
	"outlook":       {"outlook.office365.com", MailServer{"smtp-mail.outlook.com", 587, false}},
	"qq-enterprise": {"imap.exmail.qq.com", MailServer{"smtp.exmail.qq.com", 465, true}},
	"163":           {"imap.163.com", MailServer{"smtp.163.com", 465, true}},
}

func ValidProvider(provider string) bool {
	_, preset := providers[provider]
	return preset || provider == "auto" || provider == "custom"
}

func detectProvider(email string) string {
	_, domain, _ := strings.Cut(email, "@")
	switch domain {
	case "qq.com":
		return "qq"
	case "gmail.com", "googlemail.com":
		return "gmail"
	case "icloud.com", "me.com", "mac.com":
		return "icloud"
	case "outlook.com", "hotmail.com", "live.com", "msn.com":
		return "outlook"
	case "163.com":
		return "163"
	default:
		return "custom"
	}
}

func resolveIMAP(email string, input IMAPInput) (IMAPConfig, error) {
	provider := input.Provider
	if provider == "" || provider == "auto" {
		provider = detectProvider(email)
	}
	server := input.apply(MailServer{providers[provider].imapHost, 993, true})
	if server.Host == "" {
		return IMAPConfig{}, InputError("无法识别邮箱服务商，请填写 IMAP 主机或选择服务商预设")
	}
	if server.Port < 1 || server.Port > 65535 {
		return IMAPConfig{}, InputError("IMAP 端口无效")
	}
	return IMAPConfig{provider, server}, nil
}

func resolveSMTP(provider string, input *MailServerInput) (*MailServer, error) {
	server := providers[provider].smtp
	if input == nil {
		if server.Host == "" {
			return nil, nil
		}
		return &server, nil
	}
	if server.Host == "" {
		server.Port, server.Secure = 465, true
	}
	server = input.apply(server)
	if server.Host == "" {
		return nil, InputError("自定义 SMTP 配置必须填写 SMTP 主机")
	}
	if server.Port < 1 || server.Port > 65535 {
		return nil, InputError("SMTP 端口无效")
	}
	return &server, nil
}

func (input MailServerInput) apply(server MailServer) MailServer {
	if host := jsstring.TrimSpace(input.Host); host != "" {
		server.Host = host
	}
	if input.Port != nil {
		server.Port = *input.Port
	}
	if input.Secure != nil {
		server.Secure = *input.Secure
	}
	return server
}
