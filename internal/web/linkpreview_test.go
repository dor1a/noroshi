package web

import (
	"strings"
	"testing"

	"github.com/dor1a/noroshi/internal/i18n"
)

// A public page carries its preview in the head: the title, the description
// and the picture from the config, and the address from NOROSHI_BASE_URL.
func TestPagePreview(t *testing.T) {
	s := newTestServer(t)
	s.env.BaseURL = "https://status.example.com"
	s.SetPages(map[string]PageMeta{"home": {Description: i18n.Text{"ko": "서비스 상태", "en": "Service status"}, OGImage: "https://cdn.example.com/card.png"}})
	body := render(t, s, "page", s.pageView(samplePage(), "en", "", false, false))
	for _, want := range []string{
		`<meta name="description" content="Service status">`,
		`<meta property="og:site_name" content="Status">`,
		`<meta property="og:description" content="Service status">`,
		`<meta property="og:url" content="https://status.example.com/">`,
		`<meta property="og:image" content="https://cdn.example.com/card.png">`,
		`<meta name="twitter:card" content="summary_large_image">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("no %s in\n%s", want, body)
		}
	}
	if body := render(t, s, "page", s.pageView(samplePage(), "ko", "", true, false)); !strings.Contains(body, `<meta property="og:url" content="https://status.example.com/p/home">`) ||
		!strings.Contains(body, `<meta property="og:description" content="서비스 상태">`) {
		t.Errorf("several pages:\n%s", body)
	}
	if body := render(t, s, "page", s.pageView(samplePage(), "en", "", true, true)); strings.Contains(body, "og:") {
		t.Errorf("the admin listener has no preview:\n%s", body)
	}
	s.SetPages(map[string]PageMeta{"home": {Private: true, OGImage: "https://cdn.example.com/card.png"}})
	if body := render(t, s, "page", s.pageView(samplePage(), "en", "", false, false)); strings.Contains(body, "og:") {
		t.Errorf("a private page has no preview:\n%s", body)
	}
}

// Without a description, an image or a base URL, the preview keeps the title
// and leaves the rest out.
func TestPagePreviewBare(t *testing.T) {
	s := newTestServer(t)
	body := render(t, s, "page", s.pageView(samplePage(), "en", "", false, false))
	if !strings.Contains(body, `<meta property="og:title" content="`) || !strings.Contains(body, `<meta name="twitter:card" content="summary">`) {
		t.Errorf("no title:\n%s", body)
	}
	for _, not := range []string{`name="description"`, "og:description", "og:url", "og:image"} {
		if strings.Contains(body, not) {
			t.Errorf("%s in\n%s", not, body)
		}
	}
}

func TestPageOG(t *testing.T) {
	s := newTestServer(t)
	s.env.BaseURL = "https://status.example.com"
	s.SetPages(map[string]PageMeta{"home": {}})
	o := s.pageOG("home", "Example", "Example - Outage", "en", incidentPath("home", 7), false)
	if o == nil || o.URL != "https://status.example.com/p/home/incidents/7" || o.Title != "Example - Outage" || o.SiteName != "Example" {
		t.Errorf("incident: %+v", o)
	}
	if og(incidentPage{OG: o}) != o || og(errorView{}) != nil || og(nil) != nil {
		t.Error("og does not find the view's preview")
	}
}
