package access

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &b
}

func TestAuditedNamesWhoChangedAChannel(t *testing.T) {
	f := newFakeCloudflare(t)
	a := f.joinAccess(t)
	for _, c := range []struct {
		name, token, path string
		status            int
		want              string
	}{
		{"signed in", f.token("Ana@example.com"), "/x/one/b1", 200, `[audit] ana@example.com blocked a source on "one" source "b1"`},
		{"no sign-in", "", "/x/one/b1", 200, `[audit] someone not signed in blocked a source on "one" source "b1"`},
		{"forged token", "a.b.c", "/x/one/b1", 200, `[audit] someone not signed in blocked`},
		{"join app only", f.tokenFor("eve@example.com", "aud-join"), "/x/one/b1", 200, `[audit] someone not signed in blocked`},
		{"line break in the path", "", "/x/one%0A[audit]%20boss/b1", 200, `on "one\n[audit] boss"`},
		{"refused", f.token("ana@example.com"), "/x/one/b1", 409, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			out := captureLog(t)
			mux := http.NewServeMux()
			mux.HandleFunc("POST /x/{slug}/{id}", a.Audited("blocked a source", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(c.status) }))
			r := httptest.NewRequest("POST", c.path, nil)
			if c.token != "" {
				r.Header.Set("Cf-Access-Jwt-Assertion", c.token)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != c.status {
				t.Fatalf("status %d, want %d", w.Code, c.status)
			}
			got := out.String()
			if c.want == "" && got != "" || !strings.Contains(got, c.want) || strings.Count(got, "\n") > 1 {
				t.Errorf("logged %q, want %q", got, c.want)
			}
		})
	}
}

func TestSharingChangesAreAudited(t *testing.T) {
	f := newFakeCloudflare(t)
	a := f.joinAccess(t)
	out := captureLog(t)
	boss := f.token("boss@example.com")
	_, got := sendLinks(t, a, "POST", boss, `{"group":"g-own","hours":1}`)
	link := strings.TrimPrefix(got.Created, "https://tv.example.com/join/")
	join(a, f.tokenFor("bob@example.com", "aud-join"), link)
	sendLinks(t, a, "DELETE", boss, `{"id":"`+linkID(link)+`"}`)
	sendLinks(t, a, "DELETE", boss, `{"id":"nope"}`)
	for _, want := range []string{
		"[audit] boss@example.com made an invite link that works for 1h0m0s",
		"[audit] bob@example.com joined through a link from boss@example.com",
		"[audit] boss@example.com revoked an invite link made by boss@example.com",
	} {
		if strings.Count(out.String(), want) != 1 {
			t.Errorf("want one %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out.String(), link) {
		t.Error("the log holds the link's token")
	}
}
