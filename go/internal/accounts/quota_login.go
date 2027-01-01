package accounts

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// UsesQuotaLogin reports whether the local login selects the quota cache.
func (r *QuotaRefreshRequest) UsesQuotaLogin() bool {
	switch r.Harness {
	case core.HarnessKindAntigravity:
		return true
	case core.HarnessKindCodex:
		_, chatGPT := r.CodexSource.(core.CodexQuotaSourceChatGptLogin)
		return chatGPT
	default:
		return false
	}
}

// QuotaLoginChanged reads the local marker. A transient read or parse
// error is not evidence that the account changed.
func (r *QuotaRefreshRequest) QuotaLoginChanged() bool {
	login, err := r.readQuotaLogin()
	return err == nil && login != r.loginHash
}

// A missing Antigravity file means signed out. A missing Codex file keeps the
// unknown key because Codex may use the app-server's login store. A read
// error identifies no login, so it never selects either key.
func quotaLoginHash(kind core.HarnessKind, body []byte) (string, error) {
	if body == nil {
		if kind == core.HarnessKindAntigravity {
			return signedOutQuotaLogin, nil
		}
		return "", nil
	}
	login, err := jsonvalue.Parse(body)
	if _, isObject := login.(jsonvalue.Object); err != nil || !isObject {
		return "", fmt.Errorf("%s login is not a JSON object", kind)
	}
	return quotaLoginDocumentHash(kind, login), nil
}

func quotaLoginDocumentHash(kind core.HarnessKind, login any) string {
	account, ok := core.QuotaLoginAccount(kind, login)
	if !ok {
		return ""
	}
	digest := sha256.Sum256([]byte("quota login\x00" + string(kind) + "\x00" + account))
	return core.LowerHex(digest[:])
}

func (r *QuotaRefreshRequest) readQuotaLogin() (string, error) {
	if !r.UsesQuotaLogin() {
		return "", nil
	}
	body, err := readQuotaMarker(core.HarnessAuthenticationMarker(r.Harness, r.SourceHome))
	if err != nil {
		return "", err
	}
	return quotaLoginHash(r.Harness, body)
}

// signedOutQuotaLogin is the login key of an Antigravity profile whose
// credential file is gone.
const signedOutQuotaLogin = "signed-out"

// An unreadable login names neither the unknown-account cache nor any
// identified account. The check reports the error and writes no row.
const unreadableQuotaLogin = "unreadable"

func (r *QuotaRefreshRequest) LoginUnreadable() bool { return r.loginHash == unreadableQuotaLogin }

// KeepLoginOnReadError preserves the identity of the same login slot across
// a transient scan failure. The next probe still reads the live credentials.
func (r *QuotaRefreshRequest) KeepLoginOnReadError(groups ...[]QuotaRefreshRequest) {
	if !r.LoginUnreadable() {
		return
	}
	for _, group := range groups {
		for _, old := range group {
			if r.ProfileID == old.ProfileID && r.Harness == old.Harness && r.SourceHome == old.SourceHome && old.UsesQuotaLogin() {
				r.loginHash = old.loginHash
				return
			}
		}
	}
}

var errQuotaLoginChanged = errors.New("quota login changed during the check")

func (r *QuotaRefreshRequest) checkQuotaLogin(body []byte, readErr error) error {
	if !r.UsesQuotaLogin() {
		return nil
	}
	if readErr != nil {
		return readErr
	}
	login, err := quotaLoginHash(r.Harness, body)
	if err != nil {
		return err
	}
	if login != r.loginHash {
		return errQuotaLoginChanged
	}
	return nil
}

func rejectedQuotaProbe(ctx context.Context, logger *slog.Logger, request *QuotaRefreshRequest, client *CodexUsageClient, err error) (QuotaRefreshOutcome, *CodexUsageClient) {
	if client != nil {
		client.Shutdown(ctx, logger)
	}
	outcome := FailedCheck(request, err.Error()).Outcome
	outcome.SourceChanged = errors.Is(err, errQuotaLoginChanged)
	return outcome, nil
}

func readQuotaMarker(path string) ([]byte, error) {
	kind, body, err := core.ReadRegularFileChecked(path, func(_ string, info fs.FileInfo) error {
		if info.Size() > core.MaxCredentialBytes {
			return fmt.Errorf("credential marker exceeds %d bytes", core.MaxCredentialBytes)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read credential marker: %w", err)
	}
	if kind == core.RegularFileNotRegular {
		return nil, errors.New("credential marker is not a regular file")
	}
	if len(body) > core.MaxCredentialBytes {
		return nil, fmt.Errorf("credential marker exceeds %d bytes", core.MaxCredentialBytes)
	}
	return body, nil
}
