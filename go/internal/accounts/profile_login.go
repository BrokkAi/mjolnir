// Port of mj-accounts/src/profile_login.rs.

// Read-only sign-in status for configured profiles.
//
// This is deliberately separate from capability probing. A model probe
// answers what the harness offers after it starts; this answers whether a
// credential is present before anyone starts it. Settings shows the answer
// beside each profile so a signed-out profile is visible before a session
// fails.

package accounts

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ProfileLoginStatuses is the status of every profile in config, keyed by
// profile id, at the sites its sessions can use (Config.SessionSites). Each
// profile is probed concurrently under its own 10 s deadline (Rust:
// `profile_login::statuses`).
func ProfileLoginStatuses(config *core.Config, cancelled *atomic.Bool) map[string]core.LoginStatus {
	type probed struct {
		id     string
		status core.LoginStatus
	}
	results := make(chan probed, len(config.Profiles))
	var group sync.WaitGroup
	for id, profile := range config.Profiles {
		group.Add(1)
		go func() {
			defer group.Done()
			executor := core.NewCancellableProcessExecutor(cancelled).
				WithDeadline(10 * time.Second)
			result := ProfileLoginStatus(id, &profile, config.SessionSites(profile.Kind), executor)
			if executor.IsCancelled() {
				result = core.LoginStatusUnknown{Detail: fmt.Sprintf(
					"profile %s login probe cancelled or exceeded its 10 s deadline", id)}
			}
			results <- probed{id: id, status: result}
		}()
	}
	group.Wait()
	close(results)
	statuses := make(map[string]core.LoginStatus, len(config.Profiles))
	for result := range results {
		statuses[result.id] = result.status
	}
	return statuses
}

// ProfileLoginStatus is whether profile has a usable harness login or needs
// no interactive login at sites (Rust: `profile_login::status`). Settings
// offers Sign in unless it is NotRequired, so it is NotRequired only when no
// site uses the harness's own login (HarnessProfile.SignInScheme). A login
// some sessions read from their environment counts only when every site that
// uses the login has one.
func ProfileLoginStatus(profileID string, profile *core.HarnessProfile, sites []core.SessionSite, executor core.CommandExecutor) core.LoginStatus {
	scheme, loginSites := profile.SignInScheme(sites)
	readsLogin := slices.ContainsFunc(loginSites, func(site core.LaunchSite) bool { return UsesStoredLogin(profileID, profile, site) })
	switch scheme := scheme.(type) {
	case core.AuthSchemeApiKey:
		if slices.ContainsFunc(sites, func(site core.SessionSite) bool { return profile.SuppliesAPIKey(scheme.EnvKey, site.LaunchSite) }) {
			return core.LoginStatusNotRequired{Detail: scheme.EnvKey + " API key"}
		}
		return core.LoginStatusNotRequired{Detail: scheme.EnvKey + " missing"}
	case core.AuthSchemeInlineApiKey:
		return core.LoginStatusNotRequired{Detail: "inline API key"}
	case core.AuthSchemeAws:
		return core.LoginStatusNotRequired{Detail: "AWS credentials"}
	case core.AuthSchemeCloudProvider:
		return core.LoginStatusNotRequired{Detail: scheme.Provider + " credentials, not checked"}
	case core.AuthSchemeDaemon:
		return riverLoginStatus(profile, executor, sites)
	case core.AuthSchemeNoAuthentication:
		return core.LoginStatusNotRequired{Detail: "no login required"}
	case core.AuthSchemeNativeLoginStore:
		logins, err := ProfileLogins(profile)
		switch {
		case err != nil:
			return core.LoginStatusUnknown{Detail: fmt.Sprintf("could not read OpenCode logins: %v", err)}
		case logins != nil:
			return core.LoginStatusSignedIn{}
		case !readsLogin:
			return core.LoginStatusSignedIn{}
		default:
			return core.LoginStatusSignedOut{}
		}
	case core.AuthSchemeNativeLogin:
		if !readsLogin {
			return core.LoginStatusSignedIn{}
		}
		return nativeLoginStatus(profile, loginSites[0], executor)
	}
	panic(fmt.Sprintf("unclassified auth scheme %T", scheme))
}

// UsesStoredLogin is whether a session at site authenticates with the
// profile's stored login: its scheme there is the harness's own login
// (AuthScheme.SyncsLogin), and neither a Claude token nor an OpenCode provider
// key in the launch environment stands in for it. The stored login is the
// same for every such site.
func UsesStoredLogin(profileID string, profile *core.HarnessProfile, site core.LaunchSite) bool {
	switch profile.AuthSchemeAt(nil, site).(type) {
	case core.AuthSchemeNativeLogin:
		return !ClaudeTokenSupplied(profileID, profile, site)
	case core.AuthSchemeNativeLoginStore:
		return len(profile.OpencodeEnvironmentLogins(site)) == 0
	case core.AuthSchemeApiKey, core.AuthSchemeInlineApiKey, core.AuthSchemeAws,
		core.AuthSchemeDaemon, core.AuthSchemeCloudProvider, core.AuthSchemeNoAuthentication:
		return false
	}
	panic("unclassified auth scheme")
}

// nativeLoginStatus is the AuthScheme::NativeLogin arm of ProfileLoginStatus.
// site is one that uses the login.
func nativeLoginStatus(profile *core.HarnessProfile, site core.LaunchSite, executor core.CommandExecutor) core.LoginStatus {
	//
	// On a Mac the Keychain item is the only Claude login; a
	// `.credentials.json` there (a profile home's, or Claude Code's
	// plaintext fallback) is not one. A Mac without the item is signed out,
	// and `mj login` fixes it.
	if _, keychain := profile.Kind.LoginStore(core.HarnessHostCurrent(), profile.Home).(core.HarnessLoginStoreMacKeychain); keychain {
		login, err := ReadClaudeKeychainLogin(executor)
		if err != nil {
			return core.LoginStatusUnknown{Detail: fmt.Sprintf(
				"could not read the Claude login from the macOS Keychain: %v", err)}
		}
		switch login := login.(type) {
		case KeychainLoginMissing:
			return core.LoginStatusSignedOut{}
		case KeychainLoginUnreadable:
			return core.LoginStatusUnknown{Detail: fmt.Sprintf(
				"the macOS Keychain could not be read (security exited with status %d)", login.Status)}
		default:
			return core.LoginStatusSignedIn{}
		}
	}
	if !HarnessIsAuthenticatedWithExecutor(profile, site, executor) {
		return core.LoginStatusSignedOut{}
	}
	// Authenticated, but a recorded access-token expiry is worth calling
	// out. Harnesses with no expiry record simply stay "signed in".
	snapshot, bytes, err := core.ReadCredentialFile(profile.Kind, profile.AuthenticationMarkerAt(nil, site))
	if err != nil {
		return core.LoginStatusUnknown{Detail: fmt.Sprintf("could not read credentials: %v", err)}
	}
	if !snapshot.Present {
		return core.LoginStatusSignedIn{}
	}
	if !core.CredentialIsJSON(profile.Kind, bytes) {
		return core.LoginStatusUnknown{Detail: "the credential file is not valid JSON"}
	}
	expiry, ok := core.CredentialExpiry(profile.Kind, bytes)
	if !ok && profile.Kind == core.HarnessKindGrok {
		expiry, ok = core.CredentialFreshness(profile.Kind, bytes)
	}
	if ok && expiry <= core.EpochMillis() {
		return core.LoginStatusExpired{}
	}
	return core.LoginStatusSignedIn{}
}
