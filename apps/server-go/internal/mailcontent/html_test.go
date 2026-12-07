package mailcontent

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestCleanHTMLRasterDataURLs(t *testing.T) {
	tests := []struct {
		name, input, want string
	}{
		{"png", "DaTa:ImAgE/PnG;ChArSeT=UTF-8; BaSe64 ,iVBO \tRw0K\r\nGgo=", "data:image/png;base64,iVBORw0KGgo="},
		{"max metadata", "data:image/png;charset=" + strings.Repeat("a", maxDataURLMetadataBytes-len("image/png;charset=;base64")) + ";base64,iVBORw0KGgo=", "data:image/png;base64,iVBORw0KGgo="},
		{"jpeg", "data:image/jpeg;base64,/9j/", "data:image/jpeg;base64,/9j/"},
		{"jpg", "data:IMAGE/JPG;base64,/9j/", "data:image/jpeg;base64,/9j/"},
		{"gif87a", "data:image/gif;base64,R0lGODdh", "data:image/gif;base64,R0lGODdh"},
		{"gif89a", "data:image/gif;base64,R0lGODlh", "data:image/gif;base64,R0lGODlh"},
		{"webp", "data:image/webp;base64,UklGRgAAAABXRUJQ", "data:image/webp;base64,UklGRgAAAABXRUJQ"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := `<img src="` + tt.input + `" style="background-image:url('` + tt.input + `')">`
			want := `<img src="` + tt.want + `" style="background-image:none" />`
			if got := CleanHTML(input, nil); got != want {
				t.Fatalf("CleanHTML = %q, want %q", got, want)
			}
		})
	}
}

func TestCleanHTMLElectricityNotice(t *testing.T) {
	const image = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGNgYGAAAAAEAAH2FzhVAAAAAElFTkSuQmCC"
	const label = "\u56de\u5230\u9996\u9875"
	const input = `<body style="text-align:center;background-color:#C1C1c1;"><img src="` + image + `"/><a name="head"></a><a href="#head">` + label + `</a></body>`
	got := CleanHTML(input, nil)
	for _, want := range []string{`style="text-align:center;background-color:#C1C1c1;"`, `src="` + image + `"`, `<a name="head"></a>`, label} {
		if !strings.Contains(got, want) {
			t.Errorf("CleanHTML = %q, missing %q", got, want)
		}
	}
}

func TestCleanHTMLRejectsUnsafeDataURLs(t *testing.T) {
	tests := map[string]string{
		"base64 svg":           "data:image/svg+xml;base64,PHN2Zz4=",
		"raw svg":              "data:image/svg+xml,<svg>",
		"html type":            "data:text/html;base64,iVBORw0KGgo=",
		"mismatched raster":    "data:image/jpeg;base64,iVBORw0KGgo=",
		"svg disguised as png": "data:image/png;base64,PHN2Zz4=",
		"short webp":           "data:image/webp;base64,UklGRldFQlA=",
		"missing base64":       "data:image/png,iVBORw0KGgo=",
		"base64 with value":    "data:image/png;base64=true,iVBORw0KGgo=",
		"base64 before param":  "data:image/png;base64;charset=utf-8,iVBORw0KGgo=",
		"base64 inside param":  "data:image/png;charset=&quot;ignored;base64,iVBORw0KGgo=",
		"illegal base64":       "data:image/png;base64,iVBORw0K!go=",
		"unicode whitespace":   "data:image/png;base64,iVBORw0K\u00a0Ggo=",
		"missing padding":      "data:image/png;base64,iVBORw0KGgo",
		"oversized metadata":   "data:image/png;charset=" + strings.Repeat("a", maxDataURLMetadataBytes-len("image/png;charset=;base64")+1) + ";base64,iVBORw0KGgo=",
		"long without comma":   "data:image/png;base64;" + strings.Repeat("a", maxDataURLMetadataBytes+10),
		"empty payload":        "data:image/png;base64,",
	}
	for name, value := range tests {
		t.Run(name, func(t *testing.T) {
			if got := CleanHTML(`<img src="`+value+`">`, nil); got != `<img />` {
				t.Errorf("CleanHTML img = %q", got)
			}
			if got := CleanHTML(`<div style="background-image:url(`+value+`)"></div>`, nil); got != `<div style="background-image:none"></div>` && got != `<div></div>` {
				t.Errorf("CleanHTML CSS = %q", got)
			}
		})
	}
}

func TestCleanHTMLRasterDataURLSizeLimit(t *testing.T) {
	const prefix = "data:image/png;base64,"
	data := make([]byte, maxInlineImageBytes+2)
	copy(data, "\x89PNG\r\n\x1a\n")
	for _, size := range []int{maxInlineImageBytes, maxInlineImageBytes + 1, maxInlineImageBytes + 2} {
		encoded := base64.StdEncoding.EncodeToString(data[:size])
		folded := encoded[:4] + " \t\r\n" + encoded[4:]
		got := CleanHTML(`<img src="`+prefix+folded+`">`, nil)
		if size == maxInlineImageBytes {
			if got != `<img src="`+prefix+encoded+`" />` {
				t.Fatalf("the %d-byte image was not preserved and normalized", size)
			}
		} else if got != `<img />` {
			t.Errorf("the %d-byte image was retained", size)
		}
	}
}

func TestCleanHTMLSharedInlineImageBudget(t *testing.T) {
	data := make([]byte, maxInlineImageBytes)
	copy(data, "\x89PNG\r\n\x1a\n")
	large := RasterDataURL("image/png", data)
	const small = "data:image/gif;base64,R0lGODlh"
	remaining := (10 << 20) - 3*len(large) - len(small) - len("data:image/png;base64,")
	filler := RasterDataURL("image/png", data[:base64.StdEncoding.DecodedLen(remaining)])
	input := strings.Repeat(`<img src="CID:large">`, 3) + `<img src="` + filler + `">` +
		`<style>.logo{background-image:url(cid:small)}</style><img id="over-data" src="` + small + `">` +
		`<div style="background-image:url(cid:small)"></div>` +
		`<img src="http://example.test/a"><img src="https://example.test/b">`
	got := CleanHTML(input, map[string]string{"large": large, "small": small})
	if strings.Count(got, `src="`+large+`"`) != 3 || !strings.Contains(got, `src="`+filler+`"`) {
		t.Fatal("expected the CID images and the data image to fit within the budget")
	}
	for _, want := range []string{`<style>.logo{background-image:url(` + small + `)}</style>`, `<img id="over-data" />`, `<div style="background-image:none"></div>`,
		`data-remote-src="http://example.test/a"`, `data-remote-src="https://example.test/b"`} {
		if !strings.Contains(got, want) {
			t.Errorf("CleanHTML missing %q", want)
		}
	}
	exact := &inlineImages{remaining: len(small)}
	if got := exact.image(small); got != small || exact.remaining != 0 {
		t.Fatalf("exact budget: got %q, remaining=%d", got, exact.remaining)
	}
	oneByteShort := &inlineImages{remaining: len(small) - 1}
	if got := oneByteShort.image(small); got != "" || oneByteShort.remaining != len(small)-1 {
		t.Fatalf("one-byte-short budget: got %q, remaining=%d", got, oneByteShort.remaining)
	}
}
