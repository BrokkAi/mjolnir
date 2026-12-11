package server

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// One daemon answers clients of several languages at once, so a refusal is
// worded for the request it answers: by Accept-Language, by the `language`
// query parameter where a request cannot carry a header (an event stream),
// and in English for no language or one no catalog serves, which is what
// every older client reads.
func TestRefusalsAreWordedInTheLanguageOfEachRequest(t *testing.T) {
	refuse := func(context.Context, *serverState, *http.Request) (*Response, error) {
		return nil, core.RefusalPreconditionf("Settings").WithCode("test_refusal")
	}
	fail := func(context.Context, *serverState, *http.Request) (*Response, error) {
		return nil, ApiFailureNotFoundf("Settings")
	}
	plain := func(context.Context, *serverState, *http.Request) (*Response, error) {
		return nil, core.RefusalPrecondition("Settings")
	}
	handler := NewRouter().
		Route(http.MethodGet, "/refuse", refuse).
		Route(http.MethodGet, "/fail", fail).
		Route(http.MethodGet, "/plain", plain).
		Layer(requestLanguage).
		Serve(&serverState{})
	type call struct{ target, language string }
	body := func(c call) string {
		headers := map[string]string{}
		target := c.target
		switch {
		case strings.HasPrefix(c.language, "?"):
			target += c.language
		case c.language != "":
			headers["Accept-Language"] = c.language
		}
		return getWith(handler, target, headers).Body.String()
	}
	for _, test := range []struct {
		call call
		want string
	}{
		{call{"/refuse", ""}, `"error":"Settings"`},
		{call{"/refuse", "fr"}, `"error":"Paramètres"`},
		{call{"/refuse", "fr-CA,fr;q=0.9,en;q=0.8"}, `"error":"Paramètres"`},
		{call{"/refuse", "es-MX"}, `"error":"Configuración"`},
		{call{"/refuse", "pt-BR"}, `"error":"Configurações"`},
		{call{"/refuse", "?language=fr"}, `"error":"Paramètres"`},
		{call{"/refuse", "de-DE"}, `"error":"Settings"`},
		{call{"/refuse", "not a language"}, `"error":"Settings"`},
		{call{"/fail", "fr"}, `"error":"Paramètres"`},
		// A refusal made from a sentence alone is English for everyone.
		{call{"/plain", "fr"}, `"error":"Settings"`},
	} {
		if got := body(test.call); !strings.Contains(got, test.want) {
			t.Errorf("%+v answered %s, want %s", test.call, got, test.want)
		}
	}
	// Requests in different languages at once never take each other's.
	var wait sync.WaitGroup
	for round := range 20 {
		for _, language := range []string{"fr", "", "es", "pt-BR", "fr"} {
			wait.Add(1)
			go func() {
				defer wait.Done()
				got := body(call{"/refuse", language})
				want := map[string]string{"": "Settings", "fr": "Paramètres", "es": "Configuración", "pt-BR": "Configurações"}[language]
				if !strings.Contains(got, `"error":"`+want+`"`) {
					t.Errorf("round %d: %q answered %s, want %s", round, language, got, want)
				}
			}()
		}
	}
	wait.Wait()
}
