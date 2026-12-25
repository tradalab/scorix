package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"slices"
	"strings"

	"golang.org/x/net/html"

	"github.com/tradalab/scorix/webview"
)

func (a *App) withCSP(h webview.SchemeHandler) webview.SchemeHandler {
	csp := cspValue(a.cfg.Security.CSP)
	if csp == "" {
		return h
	}
	return func(req *webview.Request) *webview.Response {
		resp := h(req)
		if resp == nil || resp.Header == nil ||
			!strings.Contains(resp.Header.Get("Content-Type"), "html") {
			return resp
		}
		var data []byte
		if resp.Body != nil {
			data, _ = io.ReadAll(resp.Body)
		}
		policy := policyFor(csp, data)
		resp.Header.Set("Content-Security-Policy", policy)
		if resp.Body != nil {
			resp.Body = bytes.NewReader(injectCSPMeta(data, policy))
		}
		return resp
	}
}

const hashedSource = "'hashed'"

func policyFor(csp string, page []byte) string {
	if !strings.Contains(csp, hashedSource) {
		return csp
	}
	return strings.ReplaceAll(csp, hashedSource, strings.Join(inlineScriptHashes(page), " "))
}

func inlineScriptHashes(page []byte) []string {
	var out []string
	z := html.NewTokenizer(bytes.NewReader(page))
	inline := false
	for {
		switch z.Next() {
		case html.ErrorToken:
			return out
		case html.StartTagToken:
			tok := z.Token()
			inline = tok.Data == "script" && !slices.ContainsFunc(tok.Attr, func(a html.Attribute) bool { return a.Key == "src" })
		case html.TextToken:
			if !inline {
				continue
			}
			sum := sha256.Sum256(z.Text())
			if src := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"; !slices.Contains(out, src) {
				out = append(out, src)
			}
		default:
			inline = false
		}
	}
}

var cspAttrEscaper = strings.NewReplacer("&", "&amp;", `"`, "&quot;")

func injectCSPMeta(page []byte, csp string) []byte {
	tag := []byte(`<meta http-equiv="Content-Security-Policy" content="` + cspAttrEscaper.Replace(csp) + `">`)
	if at := headOpenEnd(page); at >= 0 {
		out := make([]byte, 0, len(page)+len(tag))
		out = append(out, page[:at]...)
		out = append(out, tag...)
		out = append(out, page[at:]...)
		return out
	}
	return append(tag, page...)
}

func headOpenEnd(page []byte) int {
	lower := bytes.ToLower(page)
	from := 0
	for {
		i := bytes.Index(lower[from:], []byte("<head"))
		if i < 0 {
			return -1
		}
		i += from
		rest := lower[i+len("<head"):]
		if len(rest) > 0 && (rest[0] == '>' || rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\n' || rest[0] == '\r') {
			if j := bytes.IndexByte(rest, '>'); j >= 0 {
				return i + len("<head") + j + 1
			}
			return -1
		}
		from = i + len("<head")
	}
}
