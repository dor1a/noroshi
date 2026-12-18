package i18n

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// A locale key is stored the way Get asks for it, so ko-KR reaches Korean
// pages, and the same locale twice is refused.
func TestTextLocaleKeys(t *testing.T) {
	var v struct{ T Text }
	if err := yaml.Unmarshal([]byte("t:\n  en: English\n  ko-KR: 한국어\n"), &v); err != nil {
		t.Fatal(err)
	}
	if got := v.T.Get("ko"); got != "한국어" {
		t.Errorf("ko: %q", got)
	}
	if err := yaml.Unmarshal([]byte("t:\n  ko: 하나\n  ko_KR: 둘\n"), &v); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("twice: %v", err)
	}
	if err := yaml.Unmarshal([]byte("t:\n  fr: Bonjour\n"), &v); err == nil || !strings.Contains(err.Error(), "unsupported locale") {
		t.Errorf("fr: %v", err)
	}
}
