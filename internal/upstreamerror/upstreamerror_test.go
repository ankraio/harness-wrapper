package upstreamerror_test

import (
	"strings"
	"testing"

	"github.com/ankraio/harness-wrapper/internal/upstreamerror"
)

func TestDetect(t *testing.T) {
	cases := map[string]upstreamerror.Category{
		"Invalid API key · Fix external API key":                                             upstreamerror.CategoryAuthentication,
		"Invalid API key · Please run /login":                                                upstreamerror.CategoryAuthentication,
		"API key not valid. Please pass a valid API key.":                                    upstreamerror.CategoryAuthentication,
		"Incorrect API key provided: sk-xx****. You can find your key":                       upstreamerror.CategoryAuthentication,
		"Not signed in. To authenticate without a browser, run:\n  grok login --device-code": upstreamerror.CategoryAuthentication,
		"Credit balance is too low":                                                          upstreamerror.CategoryQuota,
		"API Error: 529 {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}":      upstreamerror.CategoryUnavailable,
		"Paris is the capital of France.":                                                    upstreamerror.CategoryNone,
		"":                                                                                   upstreamerror.CategoryNone,
		strings.Repeat("A long answer that explains what an invalid API key error means. ", 10): upstreamerror.CategoryNone,
	}
	for text, want := range cases {
		if got := upstreamerror.Detect(text); got != want {
			t.Errorf("Detect(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestRedact(t *testing.T) {
	text := "key sk-ant-api03-abcdefghij and xai-ABCDEFGHIJ and AIzaSyABCDEFGHIJ and Bearer abcdefghijklmnop and literal my-own-secret-value"
	redacted := upstreamerror.Redact(text, "my-own-secret-value")
	for _, secret := range []string{"sk-ant-api03", "xai-ABCDEF", "AIzaSy", "abcdefghijklmnop", "my-own-secret-value"} {
		if strings.Contains(redacted, secret) {
			t.Errorf("%q survived redaction: %s", secret, redacted)
		}
	}
	if long := upstreamerror.Redact(strings.Repeat("é", 1000)); len([]rune(long)) != 603 {
		t.Errorf("long text must be truncated to 600 characters plus an ellipsis, got %d", len([]rune(long)))
	}
}
