package api

import (
	"encoding/base64"
	"encoding/binary"
	"net/http"
	"net/url"
	"path"
	"unicode/utf8"

	"github.com/TurtleByte-IN/mailrules/ext"
)

// sourceCookie keeps a visitor's source (ext.Source) from the page they opened the app with
// to their sign-in, in a build with a module that asks for it (ext.Module.SignedUp); no
// other build sets it. It is the daemon's own cookie, HttpOnly, and SameSite=Lax, not
// Strict as the session's: the sign-in service sends the browser back from another site,
// and the cookie must come with that request.
const sourceCookie = "mailrules_source"

// wantsSource reports whether a module of the build is told of sign-ups.
func (s *server) wantsSource() bool {
	for i := range s.Modules {
		if s.Modules[i].SignedUp != nil {
			return true
		}
	}
	return false
}

// cutSource is a source value as it is kept: at most ext.SourceValueMax characters of v,
// or nothing of a v that is not valid UTF-8.
func cutSource(v string) string {
	if !utf8.ValidString(v) {
		return ""
	}
	n := 0
	for i := range v {
		if n == ext.SourceValueMax {
			return v[:i]
		}
		n++
	}
	return v
}

// sourceOf is the source a URL's query names: the first value of each of the ext.SourceNames
// that has one, cut; every other name is dropped. Nil when there is none.
func sourceOf(q url.Values) ext.Source {
	var src ext.Source
	for _, name := range ext.SourceNames() {
		if v := cutSource(q.Get(name)); v != "" {
			if src == nil {
				src = ext.Source{}
			}
			src[name] = v
		}
	}
	return src
}

// encodeSource is src as the cookie's value: for each of the ext.SourceNames in order, the
// length of its value in two bytes then the value, in URL-safe base64, so no byte of a
// value reaches a header as it came. The longest (six values of 100 four-byte characters)
// is 3216 bytes, inside the 4096 a browser keeps.
func encodeSource(src ext.Source) string {
	var b []byte
	for _, name := range ext.SourceNames() {
		b = binary.BigEndian.AppendUint16(b, uint16(len(src[name]))) // #nosec G115 -- cutSource keeps a value under 401 bytes
		b = append(b, src[name]...)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeSource reads a cookie value back, trusting none of it: the browser holds it, so
// anyone may have written it. Whatever does not parse is no source, and a value is cut
// again.
func decodeSource(value string) ext.Source {
	b, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return nil
	}
	var src ext.Source
	for _, name := range ext.SourceNames() {
		if len(b) < 2 {
			return nil
		}
		n := int(binary.BigEndian.Uint16(b))
		if b = b[2:]; len(b) < n {
			return nil
		}
		if v := cutSource(string(b[:n])); v != "" {
			if src == nil {
				src = ext.Source{}
			}
			src[name] = v
		}
		b = b[n:]
	}
	if len(b) != 0 {
		return nil
	}
	return src
}

// keepSource puts the source on the URL of a page of the app (not of a file) in the
// visitor's source cookie, replacing one already there, then serves the page. A request
// that carries a session cookie sets none: a signed-in person's source is never used, so it
// is not kept (the cookie is not checked: one that has run out counts too, and that person
// is no new visitor either). In a build where no module is told of sign-ups it is next
// itself.
func (s *server) keepSource(next http.Handler) http.Handler {
	if !s.wantsSource() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.RawQuery != "" && path.Ext(r.URL.Path) == "" && !hasSession(r) {
			if src := sourceOf(r.URL.Query()); src != nil {
				s.setSourceCookie(w, encodeSource(src), ext.SourceHours*3600)
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) setSourceCookie(w http.ResponseWriter, value string, maxAge int) {
	// Secure is off only on localhost (plain HTTP), as for the session; Lax is deliberate, see sourceCookie.
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: both exceptions are deliberate, see above
		Name: sourceCookie, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode,
	})
}

// takeSource is the source the request's cookie holds, nil for none, and deletes the
// cookie: a source is handed over at most once.
func (s *server) takeSource(w http.ResponseWriter, r *http.Request) ext.Source {
	c, err := r.Cookie(sourceCookie)
	if err != nil {
		return nil
	}
	s.setSourceCookie(w, "", -1)
	return decodeSource(c.Value)
}

// hasSession reports whether the request carries a session cookie, valid or not.
func hasSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	return err == nil && c.Value != ""
}
