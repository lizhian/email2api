package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/lizhian/email2api/apps/server-go/internal/jsstring"
)

type configObject map[string]json.RawMessage

type configValidation struct {
	FormErrors  []string            `json:"formErrors"`
	FieldErrors map[string][]string `json:"fieldErrors"`
}

func readConfigBody(w http.ResponseWriter, r *http.Request) (configObject, *configValidation) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		writeError(w, 413, "ATTACHMENT_TOO_LARGE", "附件超过系统设置的大小上限")
		return nil, nil
	case err != nil:
		writeError(w, 400, "VALIDATION_ERROR", "请求参数无效")
		return nil, nil
	}
	v := &configValidation{FormErrors: []string{}, FieldErrors: make(map[string][]string)}
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch contentType {
	case "text/plain":
		v.FormErrors = append(v.FormErrors, typeError("object", "string"))
	case "application/json":
		if !json.Valid(body) {
			writeError(w, 400, "VALIDATION_ERROR", "请求参数无效")
			return nil, nil
		}
	default:
		if len(body) != 0 {
			writeInternalError(w, errors.New("unsupported configuration request content type"))
			return nil, nil
		}
		body = nil
	}
	body = bytes.TrimSpace(body)
	if len(v.FormErrors) == 0 && jsonKind(body) != "object" {
		v.FormErrors = append(v.FormErrors, typeError("object", jsonKind(body)))
	}
	if len(v.FormErrors) != 0 {
		return nil, v
	}
	var fields configObject
	_ = json.Unmarshal(body, &fields)
	return fields, v
}

func (v *configValidation) valid(w http.ResponseWriter) bool {
	if !v.hasErrors() {
		return true
	}
	writeJSON(w, 400, map[string]any{"error": map[string]any{
		"code": "VALIDATION_ERROR", "message": "请求参数无效", "details": v,
	}})
	return false
}

func (v *configValidation) hasErrors() bool {
	return len(v.FormErrors) != 0 || len(v.FieldErrors) != 0
}

func (v *configValidation) add(field, message string) {
	v.FieldErrors[field] = append(v.FieldErrors[field], message)
}

func typeError(expected, received string) string {
	return fmt.Sprintf("Invalid input: expected %s, received %s", expected, received)
}

func jsonKind(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "undefined"
	}
	switch raw[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 'n':
		return "null"
	case 't', 'f':
		return "boolean"
	default:
		return "number"
	}
}

func configValue[T any](v *configValidation, field string, raw json.RawMessage, expected string) *T {
	if kind := jsonKind(raw); kind != expected {
		v.add(field, typeError(expected, kind))
		return nil
	}
	var value T
	_ = json.Unmarshal(raw, &value)
	return &value
}

func configString(v *configValidation, field string, raw json.RawMessage, trim bool, min, max int) *string {
	value := configValue[string](v, field, raw, "string")
	if value == nil {
		return nil
	}
	if trim {
		*value = jsstring.TrimSpace(*value)
	}
	size := len(utf16.Encode([]rune(*value)))
	if size < min {
		v.add(field, fmt.Sprintf("Too small: expected string to have >=%d characters", min))
	}
	if size > max {
		v.add(field, fmt.Sprintf("Too big: expected string to have <=%d characters", max))
	}
	return value
}

func configInt(v *configValidation, field string, raw json.RawMessage, min, max int) *int {
	if kind := jsonKind(raw); kind != "number" {
		v.add(field, typeError("number", kind))
		return nil
	}
	number, _ := strconv.ParseFloat(string(raw), 64)
	switch {
	case math.IsInf(number, 0):
		v.add(field, typeError("number", "number"))
	case math.Trunc(number) != number:
		v.add(field, typeError("int", "number"))
	default:
		if number < -9007199254740991 {
			v.add(field, "Too small: expected int to be >=-9007199254740991")
		}
		if number > 9007199254740991 {
			v.add(field, "Too big: expected int to be <=9007199254740991")
		}
		if number < float64(min) {
			v.add(field, fmt.Sprintf("Too small: expected number to be >=%d", min))
		} else if number > float64(max) {
			v.add(field, fmt.Sprintf("Too big: expected number to be <=%d", max))
		} else {
			value := int(number)
			return &value
		}
	}
	return nil
}

// Match the email format accepted by the Node API's Zod schema.
var configEmailPattern = regexp.MustCompile(`^[A-Za-z0-9_'+.\-]*[A-Za-z0-9_+\-]@([A-Za-z0-9][A-Za-z0-9\-]*\.)+[A-Za-z]{2,}$`)

func configEmail(v *configValidation, field string, raw json.RawMessage, trim bool) *string {
	value := configValue[string](v, field, raw, "string")
	if value == nil {
		return nil
	}
	if trim {
		*value = jsstring.TrimSpace(*value)
	}
	if !configEmailPattern.MatchString(*value) || strings.HasPrefix(*value, ".") || strings.Contains(*value, "..") {
		v.add(field, "Invalid email address")
	}
	if len(utf16.Encode([]rune(*value))) > 320 {
		v.add(field, "Too big: expected string to have <=320 characters")
	}
	return value
}

func configStrings(v *configValidation, field string, raw json.RawMessage, max int, item func(json.RawMessage) *string) []string {
	items := configValue[[]json.RawMessage](v, field, raw, "array")
	if items == nil {
		return nil
	}
	values := make([]string, 0, len(*items))
	for _, input := range *items {
		if value := item(input); value != nil {
			values = append(values, *value)
		}
	}
	if len(*items) > max {
		v.add(field, fmt.Sprintf("Too big: expected array to have <=%d items", max))
	}
	return values
}

func configSender(v *configValidation, raw json.RawMessage, nullable bool) *string {
	if nullable && jsonKind(raw) == "null" {
		empty := ""
		return &empty
	}
	name := configString(v, "defaultSenderName", raw, true, 0, 200)
	if name != nil && strings.ContainsAny(*name, "\r\n") {
		v.add("defaultSenderName", "发件人名称不能包含换行")
	}
	return name
}
