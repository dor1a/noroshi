package web

import "reflect"

// ogView is the Open Graph part of a public page's head: what link previews
// in chat apps and search engines show for the page.
type ogView struct {
	// SiteName is the page's title and Title what the browser tab shows.
	SiteName, Title string
	Description     string
	// URL is absolute, from NOROSHI_BASE_URL; empty without one.
	URL string
	// Image is the page's og_image, already absolute.
	Image string
}

// og is a view's ogView, or nil when the view has none, as a private page,
// the admin listener and the error page have none.
func og(v any) *ogView {
	rv := reflect.Indirect(reflect.ValueOf(v))
	if rv.Kind() != reflect.Struct {
		return nil
	}
	f := rv.FieldByName("OG")
	if !f.IsValid() || f.Kind() != reflect.Pointer || f.IsNil() {
		return nil
	}
	o, _ := f.Interface().(*ogView)
	return o
}

// pageOG is the preview of page key titled title, with the tab title tab, at
// path on the public listener. Private pages and the admin listener get none:
// previews are for links people share.
func (s *Server) pageOG(key, title, tab, locale, path string, admin bool) *ogView {
	if admin || s.private(key) {
		return nil
	}
	meta := s.pages[key]
	o := &ogView{SiteName: title, Title: tab, Description: meta.Description.Get(locale), Image: meta.OGImage}
	if base := s.env.BaseURL; base != "" {
		o.URL = base + path
	}
	return o
}
