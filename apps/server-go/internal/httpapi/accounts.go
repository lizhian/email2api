package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

type accountRoutes struct {
	db         *store.Store
	events     *events
	supervisor *accountSupervisor
}

func (a accountRoutes) list(w http.ResponseWriter, r *http.Request) {
	accounts, err := a.db.ListAccounts(r.Context())
	writeConfigResult(w, 200, accounts, err)
}

func (a accountRoutes) create(w http.ResponseWriter, r *http.Request) {
	fields, v := readConfigBody(w, r)
	if v == nil {
		return
	}
	if fields == nil {
		v.valid(w)
		return
	}
	email := configEmail(v, "email", fields["email"], false)
	password := configString(v, "password", fields["password"], false, 1, 4096)
	input := parseAccountOptions(v, fields)
	if !v.valid(w) {
		return
	}
	a.supervisor.lifecycle.Lock()
	account, err := a.db.CreateAccount(r.Context(), *email, *password, input)
	if err == nil && a.supervisor.started {
		a.supervisor.startAccount(account.ID)
	}
	a.supervisor.lifecycle.Unlock()
	writeConfigResult(w, 201, account, err)
}

func (a accountRoutes) update(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	fields, v := readConfigBody(w, r)
	if v == nil {
		return
	}
	var email, password *string
	if raw, exists := fields["email"]; exists {
		email = configEmail(v, "email", raw, false)
	}
	if raw, exists := fields["password"]; exists {
		password = configString(v, "password", raw, false, 1, 4096)
	}
	input := parseAccountOptions(v, fields)
	if !v.hasErrors() && email == nil && password == nil && input.Aliases == nil && input.IMAP == nil && !input.SMTPSet && input.DefaultSenderName == nil {
		v.FormErrors = append(v.FormErrors, "至少提供一个修改字段")
	}
	if v.hasErrors() {
		if _, err := a.db.GetStoredAccount(r.Context(), id); err != nil {
			writeConfigResult(w, 200, nil, err)
			return
		}
		v.valid(w)
		return
	}
	a.supervisor.lifecycle.Lock()
	result, err := a.db.UpdateAccount(r.Context(), id, email, password, input)
	if err == nil {
		a.events.messages(result.Reclassified)
		if result.RestartIMAP {
			a.supervisor.restartAccount(id)
		}
	}
	a.supervisor.lifecycle.Unlock()
	writeConfigResult(w, 200, result.Account, err)
}

func (a accountRoutes) reorder(w http.ResponseWriter, r *http.Request) {
	fields, v := readConfigBody(w, r)
	if v == nil {
		return
	}
	if fields == nil {
		v.valid(w)
		return
	}
	allStrings := true
	seen := make(map[string]bool)
	ids := configStrings(v, "accountIds", fields["accountIds"], 1000, func(raw json.RawMessage) *string {
		id := configValue[string](v, "accountIds", raw, "string")
		if id == nil {
			allStrings = false
			return nil
		}
		if !accountIDPattern.MatchString(*id) {
			v.add("accountIds", "Invalid UUID")
		}
		seen[*id] = true
		return id
	})
	if allStrings && len(seen) != len(ids) {
		v.FormErrors = append(v.FormErrors, "账号排序不能包含重复项")
	}
	if !v.valid(w) {
		return
	}
	accounts, err := a.db.ReorderAccounts(r.Context(), ids)
	writeConfigResult(w, 200, accounts, err)
}

func (a accountRoutes) delete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	a.supervisor.lifecycle.Lock()
	active := a.supervisor.stopAccount(id)
	err := a.db.DeleteAccount(r.Context(), id)
	if active && err != nil && !errors.Is(err, store.ErrAccountNotFound) {
		a.supervisor.startAccount(id)
	}
	a.supervisor.lifecycle.Unlock()
	writeConfigResult(w, 204, nil, err)
}

func parseAccountOptions(v *configValidation, fields configObject) store.AccountOptions {
	var input store.AccountOptions
	if raw, exists := fields["aliases"]; exists {
		input.Aliases = configStrings(v, "aliases", raw, 50, func(item json.RawMessage) *string {
			return configEmail(v, "aliases", item, true)
		})
	}
	if raw, exists := fields["imap"]; exists {
		if imap := configValue[configObject](v, "imap", raw, "object"); imap != nil {
			input.IMAP = &store.IMAPInput{Provider: "auto"}
			if raw, exists := (*imap)["provider"]; exists {
				var provider string
				if json.Unmarshal(raw, &provider) != nil || !store.ValidProvider(provider) {
					v.add("imap", `Invalid option: expected one of "163"|"auto"|"qq"|"gmail"|"icloud"|"outlook"|"qq-enterprise"|"custom"`)
				} else {
					input.IMAP.Provider = provider
				}
			}
			input.IMAP.MailServerInput = parseMailServer(v, "imap", *imap, 0)
		}
	}
	if raw, exists := fields["smtp"]; exists {
		input.SMTPSet = true
		if jsonKind(raw) != "null" {
			if smtp := configValue[configObject](v, "smtp", raw, "object"); smtp != nil {
				server := parseMailServer(v, "smtp", *smtp, 1)
				input.SMTP = &server
			}
		}
	}
	if raw, exists := fields["defaultSenderName"]; exists {
		input.DefaultSenderName = configSender(v, raw, true)
	}
	return input
}

func parseMailServer(v *configValidation, name string, fields configObject, hostMin int) store.MailServerInput {
	var server store.MailServerInput
	if raw, exists := fields["host"]; exists {
		if host := configString(v, name, raw, true, hostMin, 255); host != nil {
			server.Host = *host
		}
	}
	if raw, exists := fields["port"]; exists {
		server.Port = configInt(v, name, raw, 1, 65535)
	}
	if raw, exists := fields["secure"]; exists {
		server.Secure = configValue[bool](v, name, raw, "boolean")
	}
	return server
}

func writeConfigResult(w http.ResponseWriter, status int, value any, err error) {
	var input store.InputError
	switch {
	case err == nil && status == 204:
		w.WriteHeader(status)
	case err == nil:
		writeJSON(w, status, value)
	case errors.Is(err, store.ErrAccountNotFound):
		writeError(w, 404, "ACCOUNT_NOT_FOUND", err.Error())
	case errors.Is(err, store.ErrAccountExists):
		writeError(w, 409, "ACCOUNT_EXISTS", err.Error())
	case errors.As(err, &input):
		writeError(w, 400, "VALIDATION_ERROR", input.Error())
	default:
		writeInternalError(w, err)
	}
}
