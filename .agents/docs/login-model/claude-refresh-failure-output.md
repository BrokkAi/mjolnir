# What `claude auth login` prints when a refresh-token login fails (Claude Code 2.1.326, the pin)

Read from the pinned binary's embedded JavaScript
(`@anthropic-ai/claude-code-linux-x64/claude` in the managed install of
`claude-agent-acp-0.108.0_claude-2.1.326_pkg3`). Nothing was run. Identifiers
are the minified ones of that build.

## The handler

With `CLAUDE_CODE_OAUTH_REFRESH_TOKEN` set, `auth login` calls the refresh
exchange `ewe(...)`. Any exception ends in:

    catch(a){ ... let d=Iae(a); process.stderr.write(`Couldn't log in: ${c(a)}\n${d?d+"\n":""}`), ... process.exit(1) }
    function c(n){return n instanceof Error?n.message:String(n)}

`Iae` is non-null only for SSL errors. So stderr is `Couldn't log in: <error.message>`,
and for an axios error `error.message` is `Request failed with status code N`.

## What the exchange knows and does not print

`ewe` rethrows the axios error after classifying it for telemetry only:

    if(NYo(L))g("oauth_token_refresh","oauth_refresh_account_on_hold");
    else if(tY(L))g("oauth_token_refresh","oauth_refresh_invalid_grant");
    function tY(e){ ... status 400 or 401 ... Hs(e.response.data).code==="invalid_grant" ... }
    var xG=new Set(["invalid_client","invalid_scope","unauthorized_client"]);
    function Rja(e){ ... status 400 ... xG.has(code) }

A spent or revoked grant (`invalid_grant`) and a rejected client ID
(`invalid_client`) both answer HTTP 400 and both print
`Couldn't log in: Request failed with status code 400`. Stdout and stderr cannot tell
them apart; neither does the exit status (1).

## The one grant-specific text

    var ee="The refresh token in CLAUDE_CODE_OAUTH_REFRESH_TOKEN was used for this attempt and cannot be used again; issue a new one to retry.";

It is appended only after the exchange succeeded and the organization or gateway
check refused the new login (`await j({...f.rejection,message:`${f.rejection.message}\n${T}\n\n${ee}`})`
and `await ie(`${G.message} ${T}\n\n${ee}`)`).

## Network failures

Axios's own messages, after the same `Couldn't log in: ` prefix:
`getaddrinfo ENOTFOUND <host>`, `getaddrinfo EAI_AGAIN <host>`,
`connect ECONNREFUSED <address>`, and the timeout text. 5xx answers print
`Request failed with status code 5xx`.

## What follows for Mjolnir

`claude_refresh_failure_category` in `mj-accounts/src/claude_usage.rs` matches this
text. It once matched `Login failed: ...` and `AxiosError: ...`, which do not occur in
this build, so at the pin only the warning above was ever classified. Mjolnir treats HTTP
400, 401 and 403 and the warning as the provider's refusal of that refresh token (#1832):
the slot's renewal owner stops exchanging that token until the stored login changes or
the daemon restarts. It does not claim the grant was revoked, because a rejected client ID
answers alike. 5xx, DNS and connection refused keep the interval retry.

## When Claude Code refreshes a login by itself

The expiry check of the same build is `function iM(e,n=Date.now()){if(e===null)return!1;return n+300000>=e}`:
a login is refreshed once it is within five minutes of `expiresAt` (inclusive), and
never when `expiresAt` is null. Mjolnir does not run `claude` for usage on macOS
any more (the quota query reads the Keychain login through `security` and calls the
usage endpoint with its access token, after the slot's renewal owner has had its say),
so nothing there can reach this window; a future caller that starts Claude Code on a
login the owner holds refused must keep it outside it.
