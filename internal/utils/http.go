package utils

import (
	"errors"
	"fmt"
	"html"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/go-resty/resty/v2"
)

const (
	defaultHTTPBodyLogMaxRunes = 256
	httpBodyTruncatedSuffix    = "...(truncated)"
)

var (
	avatarSuffixRe   = regexp.MustCompile(`_(normal|bigger|mini)(\.[^/?#]+)([?#].*)?$`)
	htmlTitleRe      = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	htmlH1Re         = regexp.MustCompile(`(?is)<h1[^>]*>(.*?)</h1>`)
	htmlRayIDRe      = regexp.MustCompile(`(?i)ray\s*id:\s*(?:<[^>]+>\s*)*([0-9a-f]{8,32})`)
	htmlStripBlockRe = regexp.MustCompile(`(?is)<(script|style)[^>]*>.*?</(script|style)>|<!--.*?-->`)
	htmlTagRe        = regexp.MustCompile(`<[^>]+>`)
)

// ErrNilHTTPResponse indicates that no HTTP response was available to inspect.
var ErrNilHTTPResponse = errors.New("HTTP response is nil")

func CheckRespStatus(resp *resty.Response) error {
	if resp == nil {
		return ErrNilHTTPResponse
	}
	if resp.StatusCode() >= 400 {
		return &HttpStatusError{Code: resp.StatusCode(), Msg: resp.String()}
	}
	return nil
}

type HttpStatusError struct {
	Code int
	Msg  string
}

func (err *HttpStatusError) Error() string {
	msg := SummarizeHTTPBody(err.Msg, defaultHTTPBodyLogMaxRunes)
	if msg == "" {
		return fmt.Sprintf("HTTP Error: %d", err.Code)
	}
	return fmt.Sprintf("HTTP Error: %d %s", err.Code, msg)
}

// SummarizeHTTPBody formats an HTTP response body into a single-line, rune-bounded
// summary suitable for logs. HTML bodies are distilled to their title, heading,
// and optional Cloudflare Ray ID instead of dumping raw markup or comments.
func SummarizeHTTPBody(body string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = defaultHTTPBodyLogMaxRunes
	}
	trimmed := strings.TrimSpace(strings.TrimPrefix(body, "\ufeff"))
	if trimmed == "" {
		return ""
	}
	if isHTMLBody(trimmed) {
		return summarizeHTMLBody(trimmed, maxRunes)
	}
	return truncateRunes(collapseWhitespace(trimmed), maxRunes)
}

func isHTMLBody(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "<") {
		return false
	}
	lower := strings.ToLower(trimmed)
	return strings.Contains(lower, "<!doctype html") ||
		strings.Contains(lower, "<html") ||
		strings.Contains(lower, "<head") ||
		strings.Contains(lower, "<body") ||
		strings.Contains(lower, "<title")
}

func summarizeHTMLBody(trimmed string, maxRunes int) string {
	title := extractHTMLText(htmlTitleRe, trimmed)
	heading := extractHTMLText(htmlH1Re, trimmed)

	var rayID string
	if m := htmlRayIDRe.FindStringSubmatch(trimmed); len(m) > 1 {
		rayID = strings.TrimSpace(m[1])
	}

	var mainText string
	switch {
	case title != "" && heading != "" && !strings.Contains(strings.ToLower(title), strings.ToLower(heading)):
		mainText = title + " - " + heading
	case title != "":
		mainText = title
	case heading != "":
		mainText = heading
	default:
		stripped := htmlStripBlockRe.ReplaceAllString(trimmed, " ")
		stripped = htmlTagRe.ReplaceAllString(stripped, " ")
		mainText = collapseWhitespace(html.UnescapeString(stripped))
	}

	bodyPart := "[HTML]"
	if mainText != "" {
		bodyPart = "[HTML] " + mainText
	}
	if rayID == "" {
		return truncateRunes(bodyPart, maxRunes)
	}

	suffix := " (Ray ID: " + rayID + ")"
	suffixRunes := utf8.RuneCountInString(suffix)
	if utf8.RuneCountInString(bodyPart)+suffixRunes <= maxRunes {
		return bodyPart + suffix
	}
	if maxRunes > suffixRunes+16 {
		return truncateRunes(bodyPart, maxRunes-suffixRunes) + suffix
	}
	return truncateRunes(bodyPart+suffix, maxRunes)
}

func extractHTMLText(re *regexp.Regexp, s string) string {
	m := re.FindStringSubmatch(s)
	if len(m) < 2 {
		return ""
	}
	text := htmlTagRe.ReplaceAllString(m[1], " ")
	return collapseWhitespace(html.UnescapeString(text))
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes]) + httpBodyTruncatedSuffix
}

func IsStatusCode(err error, code int) bool {
	var e *HttpStatusError
	if !errors.As(err, &e) {
		return false
	}
	return e.Code == code
}

func StripAvatarSuffix(url string) string {
	return avatarSuffixRe.ReplaceAllString(url, "$2$3")
}
