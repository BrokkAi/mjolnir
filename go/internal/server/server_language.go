package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

type requestLanguageKey struct{}

// requestLanguage words the daemon's answers in the language of the client
// that asked. A client states its language with the standard Accept-Language
// header, or, where a request cannot carry headers (the browser's EventSource
// for the live feed), the `language` query parameter. Nothing, or a language
// no catalog serves, is English, which is what every older client has always
// been sent. The daemon itself is pinned to English (RunDaemonProcess), so
// this middleware is the only thing that decides a reader's language.
func requestLanguage(_ *serverState, r *http.Request, next Next) (*Response, error) {
	header := r.Header.Get("Accept-Language")
	if header == "" {
		header = r.URL.Query().Get("language")
	}
	localizer := l10n.For(l10n.FromAcceptLanguage(header))
	return next(r.WithContext(context.WithValue(r.Context(), requestLanguageKey{}, localizer))), nil
}

// requestLocalizer is the translator of the language the request is in:
// English for a context no request made.
func requestLocalizer(ctx context.Context) l10n.Localizer {
	if localizer, ok := ctx.Value(requestLanguageKey{}).(l10n.Localizer); ok {
		return localizer
	}
	return l10n.For(l10n.English)
}
