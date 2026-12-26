package core

import "sync"

// GithubTokenSource gives a fetch the session's GitHub token when the fetch
// uses one. The consumer decides per URL (IsGithubHTTPSURL), so an
// operation that fetches nothing over GitHub HTTPS never looks a token up
// (#2923, #3079). A nil source or a nil token means no token.
type GithubTokenSource func() (*string, error)

// Once looks the token up at most once, on first use. Concurrent fetches
// of one operation share the result.
func (s GithubTokenSource) Once() GithubTokenSource {
	if s == nil {
		return nil
	}
	return sync.OnceValues(s)
}

// FixedGithubToken is a token the caller already resolved, or nil for none.
func FixedGithubToken(token *string) GithubTokenSource {
	return func() (*string, error) { return token, nil }
}
