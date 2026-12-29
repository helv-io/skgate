# Operations

Part of the [skgate README](../README.md).

## Image tags

Image: `ghcr.io/helv-io/skgate`.

| Tag | Contents |
| --- | --- |
| `latest` | Full: proxy + managed upstreams. Adds Node.js (`npm`, `npx`), pnpm, Bun (`bun`, `bunx`), Deno, Python 3 (`pip`), `uv`/`uvx`, the .NET SDK (`dotnet`), Go, git and tini as PID 1. |
| `slim` | Proxy only: MCP and provider proxying. No runtimes; managed upstreams are unavailable. |

Release tags add versioned names: `X.Y.Z` and `vX.Y.Z` (full), `X.Y.Z-slim` and `vX.Y.Z-slim` (slim). Each release also gets `<sha12>` and `<sha12>-slim` (the 12-character commit SHA).

Both images use the same root start, `PUID`/`PGID` drop, `/data` volume and `/skgate healthcheck`.

## MCP registry

Each stable release tag is listed in the [official MCP registry](https://registry.modelcontextprotocol.io) as `io.github.helv-io/skgate`, from the Release workflow's `mcp-registry` job after the images are published.

The entry is `server.json`; both images carry the `io.modelcontextprotocol.server.name` label the registry checks.

The job logs in with GitHub OIDC (no secret), fails when `server.json` does not match the tag, and skips a version that is already listed.

## Unraid

`unraid/skgate.xml` is a Community Apps template for the `ghcr.io/helv-io/skgate:latest` image: the web port (8080), the appdata folder (`/data`) and the OIDC settings for admin sign-in (`PUBLIC_URL`, `OIDC_ISSUER`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET`), with the optional ones under Advanced.

To use it before it is listed, copy the file to `/boot/config/plugins/dockerMan/templates-user/skgate.xml` on the server and add the container from Docker, Add Container, and the `skgate` template.

`ca_profile.xml` at the repository root is the maintainer profile (a `CommunityApplications` document with the profile text, icon, web page and forum thread; the Community Apps scanner looks for it there) and `unraid/skgate.png` the icon.

Keep `/data` on a disk path (`/mnt/user/appdata` on a cache pool, or `/mnt/cache/...`). When the file system refuses SQLite's WAL journal, as some FUSE and network mounts do, skgate logs a warning and falls back to the TRUNCATE journal, which works there with less concurrency.

skgate needs an OIDC provider and a public https address, as everywhere else. Questions and support: the [Unraid forum thread](https://forums.unraid.net/topic/200787-support-skgate-an-mcp-proxy-that-just-works/).

## Upgrading

Back up `/data` (`skgate.db` and `secrets.key`), then:

```sh
docker compose pull && docker compose up -d
```

The SQLite schema migrates on start. Pin `X.Y.Z` instead of `latest` to control when you move.

## Update hint

The version number in the admin header links to the GitHub repository. It turns yellow, with the new version in its tooltip, when GitHub has a newer stable release.

skgate asks the public latest-release API without credentials, from the server, at most every six hours (an hour after a failure), keeps the answer in memory and never makes a page wait.

Offline, rate limited or an unreadable answer simply shows no hint. `UPDATE_CHECK=false` turns the check off.

## Post-quantum TLS

skgate serves plain HTTP. Your reverse proxy ends TLS, so its key exchange is the proxy's. Traefik with a current Go, nginx and Caddy with OpenSSL 3.5 or Go 1.24 offer the X25519MLKEM768 hybrid by default.

Outbound connections (OIDC providers, SI providers, upstream MCP servers, JWKS and metadata fetches) use Go's TLS client. Go 1.24 and later offer X25519MLKEM768 first, and skgate sets no curve list. The `slim` image is a static Go binary and has no other TLS stack.

The `latest` image adds runtimes whose managed servers do their own TLS. Checked against a server that supports the hybrid:

| Runtime | Offers X25519MLKEM768 | Why |
| --- | --- | --- |
| Node.js 26 | yes | bundled OpenSSL 3.5 |
| Bun | yes | its own TLS library |
| Deno | yes | its own TLS library |
| Go | yes | Go 1.24 or later |
| Python from `uv` and `uvx` | yes | the interpreter bundles OpenSSL 3.5 |
| Python 3 from the image (`pip`, `python3`) | yes | Debian 13 links OpenSSL 3.5 |
| .NET | yes | uses the system OpenSSL 3.5 |

The image is built on Debian 13 for that reason. A server that does not offer the hybrid still gets a classical exchange (X25519). Hybrid TLS protects recorded traffic, not signatures. Certificates and OIDC token signatures stay RSA or ECDSA until ML-DSA is supported by the providers and the libraries.

## Security notes

- **`/authorize`** never approves without an admin session. Order: check `client_id`, exact `redirect_uri`, redirect syntax (https, or http on loopback), `response_type=code` and PKCE S256; require OIDC (refuse if unconfigured); require an admin session (else login, then resume); apply `OIDC_ALLOWED_*`; show consent (on by default, `MCP_OAUTH_REQUIRE_CONSENT=false` turns it off); issue the code with `state` preserved. The OIDC subject and email are recorded on the code and tokens.
- **Admin access.** Every user the OIDC provider lets in is an admin, unless `OIDC_ALLOWED_EMAILS` or `OIDC_ALLOWED_GROUPS` is set. skgate logs `all OIDC users are admins (no allow-list set)` at start when it is configured without either. There are no roles.
- **Redirect origins.** Any https origin and loopback http are accepted; there is no allowlist. Anyone who can reach `/register` can register a client pointing at their own site, so an attacker must trick a signed-in admin into approving it. Consent (on by default) shows the client name and redirect host before approving (and the client ID host for metadata document clients).
- **Admin session.** A signed cookie, valid for 12 hours. **logout** (a POST) revokes it at once; the list of signed-out sessions is kept in memory, so a copied cookie works again after a restart until it expires.
- **Admin UI.** CSRF token on every POST; CSP `default-src 'self'` (no inline scripts or styles); `X-Frame-Options: DENY`. Notifications use one-shot signed HttpOnly cookies, never URL parameters.
- **Managed upstreams** (full image) execute admin-supplied commands: command execution is an admin capability. Use the `slim` image if you do not want it. See [Safety](mcp.md#safety).
- **Secrets.** Keys, upstream credentials, headers, env values and Grok tokens are displayed masked (`************abcd`); upstream secrets are encrypted at rest. Logs never contain tokens, client secrets, codes, cookies or credential headers; query values are redacted and log values are quoted.
- `?key=` is a per-key switch (a checkbox in the key's edit dialog, off by default) because URLs leak into logs, history and referrers. Only MCP endpoints accept it; a key without the switch gets 401 and the request log says why. Upgrading from the old global switch: if it was on, every existing key gets the switch once at startup; if off, none do. Keys created later start off.
- **Grok tokens** (access, refresh and id) and the admin cookie signing key are sealed at rest with `SECRETS_KEY`, or with the key file next to the database when it is unset. Plaintext tokens from earlier versions are sealed automatically at startup. Values are stored as `enc:v2:` (AES-256-GCM). A passphrase in `SECRETS_KEY` is stretched with scrypt, and skgate logs a warning recommending a random 32-byte key. Values sealed by releases before 0.27 (`enc:v1:`) are read and sealed again as `enc:v2:` at startup, so a downgrade cannot read them: back up `/data` first.
- **Managed runners** (servers, install and git steps) run as a uid and gid of their own per upstream, from 61000-64999, assigned on first start and kept in `managed/.runner-ids.json`. Each upstream's work, home, tmp and cache directories belong to its runner with mode 0750 and skgate's group, so a compromised runner cannot read `SECRETS_KEY`, the key file, the database or another upstream's files and environment. Caches are not shared, so two upstreams that use the same package download it twice. Directories left by older releases (owned by `nobody`) are handed to the new runner on the next start. A start as root re-owns the data directory to `PUID`:`PGID` and does not enter those upstream directories. It then gives each of them back to its runner, including files inside a mode 0700 directory, and only then drops root. A later start checks a stamp and the top of the data directory instead of walking the tree. skgate itself keeps only the capabilities needed to start and stop them. If it is started as a non-root user without them (for example `user:` in compose), it cannot switch users: runners then run as skgate's own user and a warning is logged.
- **Runner identity.** skgate refuses to start as `nobody` or `nogroup`, or with `PUID` or `PGID` set to 65534 or to a runner id (61000-64999); it needs access to `SECRETS_KEY` and the database, which runners must not have.
- **`/mcp`** includes remote and OpenAPI upstreams marked **In /mcp**, plus managed ones that are always on. On-demand ones are left out, so `/mcp` never starts a process. Passthrough upstreams are left out too.
- **Key limits** (optional, per virtual key; a key has none until you set them). A **rate limit** allows N `/v1` requests per minute (fixed one-minute window, kept in memory) and answers `429` with `Retry-After` beyond it; rejected requests do not count. An **MCP rate limit** does the same for MCP requests made with the key, counted separately, because one MCP session sends many small requests. Both are off until you set them. OAuth access tokens are not tied to a key and have no rate limit. An **expiration** ends the key at a moment you choose: from then on the key is refused with `401` and a message that says it expired, on `/v1` and on MCP alike, and the keys table shows it as `expired`. Type the expiration as plain text (`30d`, `2w`, `6 months`, `tomorrow`, `friday`, `2026-12-31`, `dec 31`, optionally with a time such as `5pm`); the field shows what it understood, in the server's time zone, before you save, and a date alone means the end of that day. Empty means it never expires, and moving the date brings an expired key back with the same secret. Set both under **Limits** when creating a key, or with **edit** on the key's row.

### Known trade-offs

Choices made so skgate works out of the box, with what they cost. Each was weighed after an outside review of the code.

- **skgate keeps four capabilities.** With managed runners (full image), skgate keeps CAP_SETUID, CAP_SETGID, CAP_CHOWN and CAP_KILL after it drops root, because it starts each runner as its own user and hands it its directories. Code execution inside skgate itself could use them to become root in the container. Runners get none of them. Use the `slim` image, which keeps no capabilities, if you do not need managed upstreams.
- **Client assertions are not single use.** A `private_key_jwt` assertion is checked for signature, issuer, audience and expiry, and its lifetime is capped at about five minutes, but its `jti` is not remembered. Requiring a fresh `jti` would break clients that reuse an assertion until it expires. A stolen assertion is usable for at most those minutes.
- **Sealed values are not bound to their row.** Secrets are sealed with AES-256-GCM without associated data, so a sealed value copied into another row still opens. Doing that takes write access to the database, which already means full control of skgate.
- **`/v1` passes every OpenAI path.** A virtual key reaches the whole provider API behind it (`/files`, `/batches`, `/fine_tuning` and so on), not only chat and models. A virtual key is meant for someone you would trust with the provider account; use a provider key with narrower rights when that is not the case.
- **One process per managed stdio server.** Every client of `/mcp/{alias}` shares the server's one process and one `initialize`, as stdio has no sessions. Capabilities are the first client's, server-to-client requests (sampling, elicitation, roots) go to the most recent client that can answer them, and notifications go to every open stream. Run separate upstreams for clients that must not share state.
- **`/mcp` shares one upstream session.** The aggregated `/mcp` keeps one `Mcp-Session-Id` per remote upstream for all its callers, and follows up to 20 pages of a list, 30 seconds for each request and 2 minutes for the whole list. An upstream that is slower than that is skipped for that list, and the reason is logged. Upstreams that keep per-user state are better used on `/mcp/{alias}`.
- **Authenticated requests are trusted with their size.** JSON-RPC batches (up to the 16 MB body limit) and `/messages` posts are not capped by count. Only someone with a key or token can send them.
- **One salt for every passphrase.** A `SECRETS_KEY` passphrase is stretched with scrypt and a fixed salt, so the same passphrase opens the same database anywhere (a restored backup, a second instance). Guessing a weak passphrase is slow, not impossible: a random 32-byte key avoids the question, and skgate logs a warning until it gets one.
- **Runner caches are not shared.** Each managed upstream has its own uid and its own package cache, so a package used by two upstreams is downloaded and stored twice. A start reuses that cache. Unused uv and npm entries are pruned after an update and after the upstream has stayed stopped, so an old uvx environment left by a reinstall does not stay on disk.
- **Old saved addresses are kept.** An upstream saved over plain http to a public IP address by an earlier release keeps its row and fails at use, on `/mcp` as on `/mcp/{alias}`, with a clear error until it is edited to https, rather than being changed or deleted for you.
- **Managed directories may be symlinks.** skgate does not refuse an upstream's directory (or its cache folder) when that is a symlink, so a cache can live on another disk. Only skgate can create entries beside those directories, so a runner cannot swap one for a link; someone with write access to the data folder already has full control.
- **Only small requests have a time limit on their body.** Headers must arrive within 15 seconds and idle connections are closed after 2 minutes. The body of `/register`, `/token`, `/authorize` and a small admin form must arrive within four times the header time, so a client cannot hold a connection by sending it one byte at a time. Everything that streams or uploads (`/v1`, `/mcp`, `/sse`, `/messages`, and a large OpenAPI paste in the admin) has no limit on how long its body takes, so a large `/v1` upload over a slow link works. A slow client on those paths holds its connection until it finishes or the proxy in front gives up; the examples set both timeouts there.
- **The Unraid template uses `/mnt/user/appdata`.** `/mnt/cache` does not exist on a server without a cache pool, and a container pointed there would write into memory and lose its data at reboot. skgate falls back to the TRUNCATE journal on the user share and logs a warning. Move the folder to a pool path when you have one.
- **A new client has no head start.** Registered clients are evicted by use, then by age, beyond 500 rows, and only a client holding a live token is exempt. A flood of registrations cannot push out a client in use, at the cost that a client registered moments ago, and not yet signed in, can be pushed out by a larger flood.
- **Rate limits use a fixed window.** A key may send up to twice its limit across a minute boundary, on `/v1` and on MCP alike. MCP requests made with an OAuth access token are not limited. It is simple, kept in memory and predictable in the keys table.
- **Shallow health and logs.** `/healthz` answers `ok` while the process serves HTTP, without querying the database, and the request log covers the OAuth and MCP paths, not `/v1` or admin changes. Base images in the Dockerfile follow version tags, not digests, so rebuilds pick up security updates.

### Logging

Requests to `/authorize`, `/token`, `/revoke`, `/register`, `/.well-known/*`, `/admin/oidc/*`, `/mcp`, `/sse` and `/messages` are logged as one line with `method`, `path`, `status`, `dur`, `client_id`, `redirect_host`, `ua`, `origin`, upstream fields and, on every 4xx/5xx, a `reason`.

`LOG_LEVEL=debug` adds the redacted query, remote address, credential carriers present (never values), response size and notes.
