// Package upstreamerror recognises provider errors that a harness prints as if they were
// the model's answer, and redacts credentials from any upstream text before it reaches a
// client or a log.
//
// Claude Code, for example, exits with a result whose text is "Invalid API key · Fix
// external API key". A wrapper that forwards that text as a completion hands the client a
// fake answer with HTTP 200.
package upstreamerror

import (
	"regexp"
	"strings"
)

// maximumErrorLength bounds the text Detect treats as a possible error. Real answers that
// merely mention API keys are usually longer; provider error lines are short.
const maximumErrorLength = 400

// Category says what kind of provider error the text describes.
type Category string

// Categories of detected errors.
const (
	CategoryNone           Category = ""
	CategoryAuthentication Category = "authentication"
	CategoryQuota          Category = "quota"
	CategoryUnavailable    Category = "unavailable"
)

type pattern struct {
	expression *regexp.Regexp
	category   Category
}

var patterns = []pattern{
	{regexp.MustCompile(`(?i)\binvalid (x-)?api[ _-]?key\b`), CategoryAuthentication},
	{regexp.MustCompile(`(?i)\bapi key not valid\b`), CategoryAuthentication},
	{regexp.MustCompile(`(?i)\bincorrect api key provided\b`), CategoryAuthentication},
	{regexp.MustCompile(`(?i)\bauthentication[_ ](error|failed|required)\b`), CategoryAuthentication},
	{regexp.MustCompile(`(?i)\b(please run /login|not logged in|not signed in|oauth token (has )?expired)\b`), CategoryAuthentication},
	{regexp.MustCompile(`(?i)\b(401|403) (unauthorized|forbidden)\b`), CategoryAuthentication},
	{regexp.MustCompile(`(?i)\bapi_key_invalid\b`), CategoryAuthentication},
	{regexp.MustCompile(`(?i)\bcredit balance is too low\b`), CategoryQuota},
	{regexp.MustCompile(`(?i)\b(insufficient_quota|quota exceeded|resource_exhausted|rate limit (reached|exceeded))\b`), CategoryQuota},
	{regexp.MustCompile(`(?i)\b(overloaded_error|service unavailable|model is overloaded)\b`), CategoryUnavailable},
	{regexp.MustCompile(`(?i)^\s*api error\b`), CategoryUnavailable},
}

// Detect reports whether text, offered as a model answer, is a provider error. It only
// inspects short texts, so an answer that discusses API keys at length is not mistaken for
// an error.
func Detect(text string) Category {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || len(trimmed) > maximumErrorLength {
		return CategoryNone
	}
	return Classify(trimmed)
}

// Classify reports the category of a text already known to be an error message, such as
// a harness's error field. It returns CategoryNone when no pattern matches.
func Classify(text string) Category {
	for _, candidate := range patterns {
		if candidate.expression.MatchString(text) {
			return candidate.category
		}
	}
	return CategoryNone
}

var credentialPatterns = []*regexp.Regexp{
	regexp.MustCompile(`sk-ant-[A-Za-z0-9_\-*]{6,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9_\-*]{6,}`),
	regexp.MustCompile(`xai-[A-Za-z0-9_\-*]{6,}`),
	regexp.MustCompile(`AIza[A-Za-z0-9_\-*]{6,}`),
	regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._\-*]{8,}`),
}

// Redact removes known credential shapes and the given literal secrets from text, and
// bounds its length so upstream output cannot flood a response or a log line.
func Redact(text string, secrets ...string) string {
	for _, secret := range secrets {
		if len(secret) >= 4 {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	for _, expression := range credentialPatterns {
		text = expression.ReplaceAllStringFunc(text, func(match string) string {
			if strings.HasPrefix(strings.ToLower(match), "bearer") {
				return "Bearer [redacted]"
			}
			return "[redacted]"
		})
	}
	const maximumLength = 600
	text = strings.TrimSpace(text)
	if runes := []rune(text); len(runes) > maximumLength {
		text = string(runes[:maximumLength]) + "..."
	}
	return text
}
