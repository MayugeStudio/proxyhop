# proxyhop

A local proxy for laptops that move between networks. It uses your campus or
corporate proxy when that proxy is reachable, and connects directly when it
is not.

You point `HTTP_PROXY` / `HTTPS_PROXY` at proxyhop once and never change them
again.

[日本語版 README](README.ja.md)

## How it works

```
app ──HTTPS_PROXY──> proxyhop (127.0.0.1:3128) ──┬─> upstream proxy ──> internet
                                                 └─> direct ──────────> internet
```

- proxyhop checks whether your upstream proxy accepts a TCP connection. If it
  does, you are on that network, so proxyhop uses it. If not, it goes direct.
- The decision is cached for 30 seconds (`decision_ttl`). While apps keep
  connecting, it is re-checked in the background before it runs out, so no
  request waits for the check.
- If a connection through the upstream fails, proxyhop skips that upstream for
  60 seconds (`failure_cooldown`) and retries the same request on the next
  option. The app sees a slow request, not an error.
- You can add extra conditions (DNS suffix, gateway, a hostname that must
  resolve) when the TCP check alone is not enough.

## Install

### Windows

Requires Go 1.26+.

```powershell
git clone https://github.com/MayugeStudio/proxyhop
cd proxyhop
.\install\windows\install-startup.ps1
```

The installer:

1. builds `proxyhop.exe` (for the terminal) and `proxyhopw.exe` (no console
   window, for running in the background) into
   `%LOCALAPPDATA%\Programs\proxyhop`
2. adds that folder to your user PATH
3. adds a Startup shortcut, so proxyhop starts when you sign in
4. starts proxyhop now
5. sets `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` for your user

Then **sign out and back in once**, so every app picks up the variables.

Logs go to `%LOCALAPPDATA%\proxyhop\proxyhop.log`.

To uninstall (also clears the variables):

```powershell
.\install\windows\install-startup.ps1 -Uninstall
```

### macOS

Requires Go 1.26+.

1. Build and install it:

   ```bash
   go install github.com/MayugeStudio/proxyhop/cmd/proxyhop@latest
   ```

   It goes into `$(go env GOPATH)/bin` (usually `~/go/bin`). Add that folder
   to your PATH if it is not there yet.

2. Start it at login with launchd:

   ```bash
   git clone https://github.com/MayugeStudio/proxyhop
   cd proxyhop
   sed "s#/usr/local/bin/proxyhop#$(which proxyhop)#" install/launchd/io.github.proxyhop.plist \
     > ~/Library/LaunchAgents/io.github.proxyhop.plist
   launchctl load -w ~/Library/LaunchAgents/io.github.proxyhop.plist
   proxyhop status
   ```

   launchd starts proxyhop again if it stops. Logs go to `/tmp/proxyhop.log`,
   which macOS clears when it restarts.

3. Point terminal apps at it:

   ```bash
   echo 'eval "$(proxyhop env)"' >> ~/.zshrc
   ```

   Open a new terminal to pick it up.

4. Point desktop apps at it. On macOS, apps opened from the Dock or Finder do
   not read `~/.zshrc`, and most of them (browsers, Slack and other Electron
   apps) use the system proxy settings instead of `HTTP_PROXY`. So set the
   system proxy too:

   ```bash
   networksetup -setwebproxy Wi-Fi 127.0.0.1 3128
   networksetup -setsecurewebproxy Wi-Fi 127.0.0.1 3128
   ```

   This is set per network service. If you also use wired LAN, find its name
   with `networksetup -listallnetworkservices` and run the same commands for
   it. You can also set it in System Settings → Network → (service) →
   Details → Proxies. Apps that ignore the system proxy settings still go
   direct.

To uninstall:

```bash
launchctl unload -w ~/Library/LaunchAgents/io.github.proxyhop.plist
rm ~/Library/LaunchAgents/io.github.proxyhop.plist
networksetup -setwebproxystate Wi-Fi off
networksetup -setsecurewebproxystate Wi-Fi off
rm "$(which proxyhop)"
```

Then remove the `eval "$(proxyhop env)"` line from `~/.zshrc`.

### Linux

```bash
go install github.com/MayugeStudio/proxyhop/cmd/proxyhop@latest
```

Then start it at login with systemd:

```bash
mkdir -p ~/.config/systemd/user
cp install/systemd/proxyhop.service ~/.config/systemd/user/
systemctl --user enable --now proxyhop
```

And point your shell at it:

```bash
eval "$(proxyhop env)"
```

## Set up your proxy

Without a config file, proxyhop sends everything direct. To use an upstream
proxy:

1. Create the config file:

   ```bash
   proxyhop init
   ```

2. Edit it and set your proxy's address:

   ```toml
   [[profile]]
   name = "work"
   upstream = "http://proxy.example.com:8080"
   ```

3. Check what proxyhop would choose on the current network:

   ```bash
   proxyhop probe
   ```

   ```
   -> work  (proxy.example.com:8080)
        pass  proxy.example.com:8080 answered

   chosen   work -> proxy.example.com:8080 (...)
   ```

4. Restart proxyhop. It only reads the config at startup.

   ```bash
   proxyhop restart
   ```

   If you installed it as a service on Linux or macOS, restart it through the
   service manager instead, so the service manager keeps track of it:

   ```bash
   systemctl --user restart proxyhop                       # Linux
   launchctl kickstart -k gui/$(id -u)/io.github.proxyhop  # macOS
   ```

5. Confirm it picked up the file:

   ```bash
   proxyhop status
   ```

## Commands

| Command | What it does |
| --- | --- |
| `proxyhop init` | Write a starter config file. |
| `proxyhop probe` | Show which profile would be chosen here, and why. |
| `proxyhop status` | Show the current route and traffic counters of the running proxyhop. |
| `proxyhop start` | Run in the background, with no window. Does nothing if it is already running. Logs go to `%LOCALAPPDATA%\proxyhop\proxyhop.log` (Windows), `~/.cache/proxyhop/proxyhop.log` (Linux) or `~/Library/Caches/proxyhop/proxyhop.log` (macOS). |
| `proxyhop stop` | Stop the running proxyhop. |
| `proxyhop restart` | Stop, then start. Run this after editing the config. |
| `proxyhop run` | Run in the foreground. `-v` logs every connection; `--log-file` writes logs to a file. |
| `proxyhop env` | Print the lines that set `HTTP_PROXY` etc. `--shell posix\|powershell\|cmd`. |

## Check that it's working

```bash
proxyhop status
```

```json
{
  "upstream": "direct",
  "reason": "no profile matched",
  "config": "C:\Users\you\AppData\Roaming\proxyhop\proxyhop.toml",
  "uptime_seconds": 5400,
  "connections": {
    "active": 3,
    "total": 812,
    "direct": 805,
    "via_upstream": 0,
    "failed": 7,
    "failovers": 0
  },
  "last_failure": { "at": "2026-12-06T11:42:10+09:00", "error": "direct connection to example.invalid:443 failed: ..." }
}
```

| Field | Meaning |
| --- | --- |
| `upstream`, `reason` | Where traffic goes right now, and why. |
| `config` | The config file in use. `null` means none, so everything goes direct. |
| `uptime_seconds` | Time since proxyhop started. A small number you didn't expect means it restarted. |
| `connections.active` | Requests being relayed right now. |
| `connections.total` | Requests handled since start. If this grows as you use apps, traffic is going through proxyhop. |
| `connections.direct` / `via_upstream` | Successful requests, by route. |
| `connections.failed` | Requests proxyhop could not connect. |
| `connections.failovers` | Times an upstream failed and proxyhop retried on the next option. |
| `last_failure` | The most recent failed request. |

No answer at all means proxyhop is not running. See the next section.

## When every app goes offline at once

If Claude Code, Codex, git, npm and so on all lose their connection together,
proxyhop has probably stopped. Apps that use `HTTPS_PROXY` do not fall back to
a direct connection.

1. Run `proxyhop status`.
   - It answers: proxyhop is fine. Run `proxyhop probe` to check the upstream.
   - No answer on Windows: read `%LOCALAPPDATA%\proxyhop\proxyhop.log`, then
     run `proxyhop start`.
   - No answer on macOS: read `/tmp/proxyhop.log`, then run
     `launchctl kickstart -k gui/$(id -u)/io.github.proxyhop`.
2. To get online while you investigate, bypass proxyhop in one shell:
   - PowerShell: `Remove-Item Env:HTTP_PROXY, Env:HTTPS_PROXY`
   - bash: `unset HTTP_PROXY HTTPS_PROXY`

   On macOS, desktop apps also need the system proxy turned off:
   `networksetup -setwebproxystate Wi-Fi off` and
   `networksetup -setsecurewebproxystate Wi-Fi off`.
3. To remove proxyhop completely, run the uninstaller and sign out and back in.

## Configuration

### Location

| OS | Path |
| --- | --- |
| Windows | `%APPDATA%\proxyhop\proxyhop.toml` |
| macOS | `~/Library/Application Support/proxyhop/proxyhop.toml` |
| Linux | `$XDG_CONFIG_HOME/proxyhop/proxyhop.toml` or `~/.config/proxyhop/proxyhop.toml` |

Override with `--config <path>` or the `PROXYHOP_CONFIG` variable.

### Example

```toml
listen = "127.0.0.1:3128"

# Profiles are tried in order. The first one whose conditions all pass wins.
# If none pass, proxyhop goes direct.

[[profile]]
name = "office"
upstream = "http://proxy.office.example:8080"

[[profile]]
name = "campus"
upstream = "http://proxy01.campus.example.ac.jp:8080"
dns_suffix = ["campus.example.ac.jp"]   # only if the DNS suffix also matches

[[profile]]
name = "client"
upstream = "http://alice@proxy.client.example:3128"
upstream_password_env = "PROXYHOP_CLIENT_PASSWORD"   # password comes from this variable

[routing]
direct_hosts = ["localhost", "127.0.0.1", "::1", "*.local", ".intranet.example"]
```

### Top-level keys

| Key | Default | Meaning |
| --- | --- | --- |
| `listen` | `"127.0.0.1:3128"` | Address to listen on. |
| `probe_timeout` | `0.8` | Seconds to wait when checking an upstream. |
| `connect_timeout` | `10` | Seconds to wait when opening a connection. |
| `decision_ttl` | `30` | Seconds to reuse a routing decision. |
| `failure_cooldown` | `60` | Seconds to skip an upstream after it fails. |
| `idle_timeout` | `300` | Seconds before an idle connection is closed. |

### `[[profile]]` keys

| Key | Meaning |
| --- | --- |
| `name` | Name shown in logs and `probe`. |
| `upstream` | `"http://host:port"`, `"host:port"`, or `"direct"`. |
| `upstream_password_env` | Environment variable that holds the proxy password. |
| `probe` | Check the upstream with a TCP connection. Default: `true` (`false` for `direct`). |
| `dns_suffix` | Pass if a DNS search domain is this domain or under it. |
| `gateway` | Pass if the IPv4 default gateway is one of these. |
| `resolves` | Pass if all of these hostnames resolve. |

All conditions in a profile must pass. A `direct` profile with a condition
means "on this network, never use a proxy":

```toml
[[profile]]
name = "home"
upstream = "direct"
gateway = ["192.168.1.1"]
```

### `[routing]` keys

| Key | Default | Meaning |
| --- | --- | --- |
| `direct_hosts` | `localhost`, `127.0.0.1`, `::1`, `*.local`, `*.localhost` | Always connect to these directly. |
| `upstream_hosts` | none | Always send these through the first proxy profile, even when the decision is direct. |

`*.example.com` matches subdomains only. `.example.com` matches
`example.com` and all its subdomains.

### Proxy passwords

proxyhop sends the password with `Proxy-Authorization: Basic`. Anyone who can
read the traffic between you and the proxy can read it. NTLM and Kerberos are
not supported; if your proxy needs them, run
[px](https://github.com/genotrance/px) and use it as proxyhop's upstream.

## Limitations

- **No TLS interception.** HTTPS is relayed as-is. If your network inspects
  TLS, you still have to trust its CA certificate (and some tools, such as
  those built on Rust's `reqwest`, ignore the OS certificate store).
- **No PAC / WPAD.** Many CLI tools ignore PAC files, so proxyhop targets
  environment variables instead.
- **No SOCKS.**
- **No keep-alive for plain HTTP.** Each plain-HTTP request uses a new
  connection. HTTPS is unaffected.
- **Not a security boundary.** Keep `listen` on `127.0.0.1`. Any other address
  makes it an open proxy.

## Troubleshooting

| Symptom | Fix |
| --- | --- |
| Every app is offline at once | proxyhop has stopped. See [When every app goes offline at once](#when-every-app-goes-offline-at-once). |
| Works in the terminal, not in a GUI app | Windows: the app started before the variables were set. Sign out and back in. macOS: GUI apps do not read `~/.zshrc`. Set the system proxy (step 4 of the [macOS install](#macos)). |
| A config change has no effect | Run `proxyhop restart`. |
| Apps say the proxy refused the tunnel (Claude Code: `ERR_PROXY_TUNNEL`) and suggest checking credentials | Run `proxyhop status`. If it warns that there is no config file or no profiles, proxyhop is going direct and this network blocks that. [Set up your proxy](#set-up-your-proxy). |
| `proxyhop` is not recognized (Windows) | Open a new terminal. The installer added it to PATH, but open terminals don't see it. |
| The wrong profile is chosen | Run `proxyhop probe`. It shows every check and its result. |
| Always direct, even on the proxy's network | Increase `probe_timeout`. |
| A host should skip the proxy | Add it to `routing.direct_hosts`. |
| Certificate errors | Your network inspects TLS. See [Limitations](#limitations). |

## Development

```bash
go vet ./...
go test ./...
```

The tests run a real proxyhop against fake upstream proxies and servers on
loopback.

## License

MIT
