# chainmail operations runbook

The runbook has moved to the Operations section of the documentation site: https://chainmail.sh/docs/operations/health

Cutting a release is now at https://chainmail.sh/docs/developers/releasing.

## Refused logins

`chainmail accounts list` shows each account's auth state in its STATE column:

| State | Meaning |
|---|---|
| `ok` | The credentials are stored and no server has refused them. |
| `retrying` | A server refused a password or token that logged in before. The DETAIL column says, for IMAP and SMTP, when chainmail tries it again, or that the next login, such as the next send, does. |
| `auth required` | The credentials are missing, or a server refused them for good. The DETAIL column says what to run. |

A server can refuse a good password for a while. Mailwright answers a login past its per-account session cap with a NO that carries no response code, which reads the same as a wrong password. So chainmail parks an account at once only when its credentials have never logged in over IMAP or SMTP since they were stored. A calendar request that succeeds proves nothing, since a calendar server may answer without checking credentials. A refusal of credentials that have logged in leaves the account `retrying`:

- IMAP and SMTP each keep their own retry. A login that gets in over one never ends a retry of the other, and each is bounded on its own, since a server such as Hostinger counts failures of both towards a lockout.
- While IMAP is retrying, IMAP calls and watches fail with `SERVER_UNAVAILABLE` and a hint giving the next attempt, and nothing sends the credentials over IMAP until then. The same goes for sends while SMTP is retrying. Calendar requests wait for the whole of an IMAP retry, until an IMAP login gets in: a calendar server never reports a refusal, so it could otherwise resend a revoked password at every poll. They never use a retry window, which is left to mail. An SMTP retry ends only with a send, so it does not hold calendar requests.
- A send the policy holds, or one whose message fails to build, still counts an SMTP refusal its connection met. The hold saves its draft first.
- The first retry goes out 2 minutes after the refusal, the next 10 minutes after the second refusal, and the rest 30 minutes apart. Each window lets one login through, whichever caller asks first.
- A login that gets in ends that protocol's retry.
- A fourth refusal in a row parks the account as `auth required`, about 42 minutes after the first. Then run `chainmail secret set accounts/<name>`, or `chainmail auth login <name>` for an OAuth account.

A refusal of an IMAP login while other IMAP sessions of the account are logged in with the same credentials is read as the server's session limit, not a bad password. That holds after the same password is stored again, too. The limit is only inferred, so no limit is recorded for it. The first two such refusals in a row change nothing else. Later ones start a retry, one login per window, and do not count towards the fourth refusal that parks.

The connection pool is capped at the connections it holds when such a refusal comes, at none if it holds none, so it stops dialing past the server's table: dials already waiting to log in send nothing, and wait for a connection to come back. A watch that meets the table makes the pool give up a seat. A login that gets in and leaves the account holding more seats than at the refusal raises the cap by one. A capped pool calls with no connection open fail at once with `SERVER_UNAVAILABLE` rather than wait.

While the pool is capped, every 30 minutes a connection that comes back checks the password: in one step, with no other login of the account between, it logs out and logs in again into the seat it freed. That seat is known to be free, so the check shows whether the password still works: a working one gets back in, and a refused one counts as a refusal of the password. While IMAP waits for a retry window, the check sends nothing and keeps the connection. A call whose dial meets the full table while the pool holds connections waits for one of them rather than fail. The cap also lapses, 30 minutes after it was set, so the pool finds seats other clients gave up. A dial past a lapsed cap, while the pool holds connections that logged in, is a growth probe. While an IMAP login got in within the hour, and IMAP is not retrying, a growth probe's refusal is the table, and counts nowhere. Otherwise it counts as any refusal does. Each refused probe doubles the next lapse, up to 16 hours.

Refusals while sessions of the credentials are open are still bounded: the sixth refused retry window parks the account, about 2 hours 12 minutes after the retry began, with a hint that says the server kept refusing the password while an older session of it stayed logged in. That is what a password changed on the server under a long-lived IDLE session looks like. Some shapes look the same, and park too, after a few hours: other mail clients holding every seat chainmail's pool could use, an account whose watched folders alone fill the server's table, so the pool holds no connection of its own, and connections that stay busy for hours without ever coming back to the pool, so no seat is ever freed to check the password on. Store the same password again to start over, and watch fewer folders than the server allows sessions. SMTP refusals are never read as a session limit, but an open IMAP session of the same credentials proves them against an SMTP refusal.

`chainmail accounts probe`, which also runs after `chainmail secret set`, opens connections until the server refuses one. While it runs, every other IMAP login of the account waits until it has logged out, so none of them meets the session table the probe fills. Sends and calendar requests go on.

The daemon logs each step at INFO or WARN with the account and protocol: a refusal that starts retrying, each retry, a login that works again, and parking.

A held send counts its SMTP refusal only when the refusal arrived before the hold cancelled the dial. A held send whose dial took an open SMTP retry window uses the window up, so the next send may wait for the following one.

The retry state and the parked state live in the daemon's memory. A restart forgets both: a parked account tries its stored credentials once more, and a retrying one starts over as if nothing had been refused.

## Calendars

### Calendar sync state

`chainmail cache status` prints a second table when any account has a calendar store. It has one line per account, with the calendar state, the last sync, the number of calendars and events, and the last error. The states are:

| State | Meaning |
|---|---|
| `ready` | The last sync finished. Reads answer from `calendar.db`. |
| `syncing` | No sync has finished since the daemon started. |
| `auth_required` | The calendar server refused the account's credentials. |
| `error` | The last sync failed for another reason, such as a server that did not answer. |

Calendar reads on an account before its first sync finishes exit 7 with `CACHE_NOT_READY`. After that, reads answer from `calendar.db` in every state, with what the last good sync stored. A failing account tries again after its poll interval, then doubles the wait up to 30 minutes. A daemon restart syncs every account at once.

### `auth_required`

An `auth_required` line affects only calendars. Mail on the account keeps working, and the daemon does not park the account. Calendar calls that reach the server, and reads before the first sync, exit 5 with `AUTH_REQUIRED` and the hint `run: chainmail auth login <account>`.

On a Google account, the usual cause is a refresh token from before calendars, which lacks the calendar scopes. Add the scopes `calendar.events`, `calendar.calendarlist.readonly` and `calendar.freebusy` to the client's consent screen in the Google Cloud console, then run `chainmail auth login <account>`. The syncer picks up the new token at its next try. Restart the daemon to sync at once. To keep a Google account off calendars instead, set `store = "none"` in its `[accounts.<name>.calendar]` table.

### Keycloak and other issuer clients

An `[oauth_clients.<name>]` table with an `issuer` takes its endpoints from `<issuer>/.well-known/openid-configuration`. The daemon fetches that document once per client and keeps it until it restarts. Such a client is public, so it needs no `oauth_clients/<name>` secret in the vault, and the token requests carry no client secret.

- The client must allow PKCE and the loopback redirect `http://127.0.0.1:53682/`.
- Give the client offline access, such as the `offline_access` scope in `scopes`. Without it there is no refresh token, and the login fails with a hint that says so.
- The access token must carry the audience the mail and CalDAV server expects. For Mailwright that is an audience mapper on the Keycloak client.

After a change to the client in Keycloak, run `chainmail auth login <account>` again.

### `tls_server_name`

An account's `imap` and `smtp` tables take `tls_server_name` when the host chainmail dials is not the name on the server's certificate. An internal load balancer in front of Mailwright is one case:

```toml
imap = { host = "mailwright-nlb.internal.example.org", port = 993, security = "tls", tls_server_name = "mail.example.org" }
smtp = { host = "mailwright-nlb.internal.example.org", port = 465, security = "tls", tls_server_name = "mail.example.org" }
```

chainmail sends the name in SNI and verifies the certificate against it. A certificate error on such an account usually means the key is missing or names the wrong host.

### `calendar.db`

`calendar.db` lives in the cache directory, `[cache] dir` or the state directory by default, next to `cache.db`. On an install bootstrap made, the cache stays in the state directory: bootstrap refuses a config whose `[cache] dir` names any other directory, because it checks who can change the state directory and no other. It needs no backup. The daemon replaces a file of another schema version, or one SQLite reports as corrupt, and refills it with a full sync.

To rebuild it by hand, stop the daemon, delete `calendar.db` with its `-wal` and `-shm` files, and start the daemon. One loss comes with that. `calendar.db` also keeps the invites the cache found in mail, and the cache reads invites only from new mail, so invites from mail that arrived before the rebuild are not listed again.

### Upgrading to calendars

The upgrade applies `state.db` migration 7, which adds the four calendar event kinds. An older binary refuses the database afterwards, so take a snapshot of `state.db` before you upgrade.

### The Mailwright CalDAV suite

`stave test:caldav` runs the CalDAV store tests against a Mailwright container. The image comes from `CHAINMAIL_MAILWRIGHT_IMAGE`, best pinned by digest. Without the variable, the container tests skip.

```sh
CHAINMAIL_MAILWRIGHT_IMAGE=<registry>/mailwright@sha256:<digest> stave test:caldav
```

The image is in ECR, which only incus can reach, so CI does not run this suite. The harness pulls the image when Docker does not have it, so Docker must be logged in to the registry.
