package httpapi

import (
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

var (
	accountIDPattern = regexp.MustCompile(`^(?:[\da-fA-F]{8}-[\da-fA-F]{4}-[1-8][\da-fA-F]{3}-[89abAB][\da-fA-F]{3}-[\da-fA-F]{12}|00000000-0000-0000-0000-000000000000|ffffffff-ffff-ffff-ffff-ffffffffffff)$`)
	dateTimePattern  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T(?:[01]\d|2[0-3]):[0-5]\d(?::[0-5]\d(?:\.\d+)?)?(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)$`)
	decimalPattern   = regexp.MustCompile(`^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?$`)
)

func parseMessageQuery(rawQuery string) (store.MessageQuery, map[string][]string) {
	values := make(url.Values)
	for field := range strings.SplitSeq(rawQuery, "&") {
		key, value, _ := strings.Cut(field, "=")
		if key != "" {
			values.Add(queryUnescape(key), queryUnescape(value))
		}
	}
	query := store.MessageQuery{View: "all", Limit: 100}
	issues := make(map[string][]string)
	const arrayError = "Invalid input: expected string, received array"
	for _, field := range []struct {
		name string
		dest *string
	}{
		{"accountId", &query.AccountID},
		{"after", &query.After},
		{"before", &query.Before},
		{"cursor", &query.Cursor},
	} {
		if len(values[field.name]) > 1 {
			issues[field.name] = []string{arrayError}
		} else if values.Has(field.name) {
			*field.dest = values.Get(field.name)
		}
	}
	if values.Has("accountId") && len(issues["accountId"]) == 0 && !accountIDPattern.MatchString(query.AccountID) {
		issues["accountId"] = []string{"Invalid UUID"}
	}
	for _, name := range []string{"after", "before"} {
		if !values.Has(name) || len(issues[name]) != 0 {
			continue
		}
		value := values.Get(name)
		if !dateTimePattern.MatchString(value) {
			issues[name] = []string{"Invalid ISO datetime"}
		} else if _, err := time.Parse(time.DateOnly, value[:10]); err != nil {
			issues[name] = []string{"Invalid ISO datetime"}
		}
	}
	if len(utf16.Encode([]rune(query.Cursor))) > 1000 {
		issues["cursor"] = []string{"Too big: expected string to have <=1000 characters"}
	}
	if views := values["view"]; len(views) != 0 {
		if len(views) != 1 || (views[0] != "all" && views[0] != "unread" && views[0] != "junk") {
			issues["view"] = []string{`Invalid option: expected one of "all"|"unread"|"junk"`}
		} else {
			query.View = views[0]
		}
	}
	for _, filter := range values["filter"] {
		switch filter {
		case "verification_code", "attachment", "forwarded":
			if !slices.Contains(query.Filters, filter) {
				query.Filters = append(query.Filters, filter)
			}
		default:
			issues["filter"] = append(issues["filter"], `Invalid option: expected one of "verification_code"|"attachment"|"forwarded"`)
		}
	}
	if len(values["filter"]) > 3 {
		issues["filter"] = append(issues["filter"], "Too big: expected array to have <=3 items")
	}
	if limits := values["limit"]; len(limits) != 0 {
		query.Limit, issues["limit"] = parseLimit(strings.Join(limits, ","))
		if len(issues["limit"]) == 0 {
			delete(issues, "limit")
		}
	}
	return query, issues
}

func queryUnescape(input string) string {
	value, err := url.QueryUnescape(input)
	if err != nil {
		// Fastify keeps a malformed escape as text so field validation can reject it.
		return strings.ReplaceAll(input, "+", " ")
	}
	return value
}

func parseLimit(value string) (int, []string) {
	number := coercedNumber(value)
	switch {
	case math.IsNaN(number):
		return 0, []string{"Invalid input: expected number, received NaN"}
	case math.IsInf(number, 0):
		return 0, []string{"Invalid input: expected number, received number"}
	case math.Trunc(number) != number:
		return 0, []string{"Invalid input: expected int, received number"}
	}
	var issues []string
	if number < -9007199254740991 {
		issues = append(issues, "Too small: expected int to be >=-9007199254740991")
	}
	if number > 9007199254740991 {
		issues = append(issues, "Too big: expected int to be <=9007199254740991")
	}
	if number < 1 {
		return 0, append(issues, "Too small: expected number to be >=1")
	}
	if number > 100 {
		return 0, append(issues, "Too big: expected number to be <=100")
	}
	return int(number), nil
}

func coercedNumber(value string) float64 {
	value = strings.TrimFunc(value, func(r rune) bool {
		return r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f' || r == '\u2028' || r == '\u2029' ||
			r == '\ufeff' || unicode.Is(unicode.Zs, r)
	})
	switch value {
	case "":
		return 0
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if decimalPattern.MatchString(value) {
		number, _ := strconv.ParseFloat(value, 64)
		return number
	}
	if len(value) > 2 && value[0] == '0' {
		base := map[byte]int{'x': 16, 'o': 8, 'b': 2}[value[1]|0x20]
		if base != 0 {
			var number float64
			for _, char := range value[2:] {
				digit := strings.IndexRune("0123456789abcdef", char|0x20)
				if digit < 0 || digit >= base {
					return math.NaN()
				}
				number = number*float64(base) + float64(digit)
			}
			return number
		}
	}
	return math.NaN()
}
