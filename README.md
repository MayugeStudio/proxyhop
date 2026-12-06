# proxyhop

A local proxy that works out, per connection, whether your campus or corporate
proxy is reachable — and goes straight out when it is not.

Set `HTTPS_PROXY` to proxyhop once. Never change it again.

[日本語版 README](README.ja.md)

## The problem

Your laptop needs a proxy at work and must not use one at home. So you end up
doing one of these:

- editing environment variables every time you move, or
- keeping two shell profiles and remembering which one you sourced, or
- giving up and tethering.

It is worse than it sounds on Windows, because environment variables are
inherited at process start. A variable you change in a shell never reaches an
app you launched from the Start menu, so "it works in the terminal but not in
the GUI app" becomes a daily occurrence.

Switching the variables is the wrong layer to solve this at. proxyhop removes
the need to switch anything.

## How it decides

proxyhop listens on `127.0.0.1:3128` and holds one piece of state: which
upstream to use right now.

```
                  ┌──────────────┐    upstream reachable?
app ──HTTPS_PROXY─┤   proxyhop   ├──── yes ──> corporate proxy ──> internet
   (never changes)└──────────────┘──── no  ──> straight out ─────> internet
```

The primary signal is the most direct question available: **does the upstream
proxy accept a TCP connection?** A corporate proxy is only reachable from
inside the network that has it, so that one probe answers "where am I?" without
being told anything about your networks.

A profile with nothing but an upstream address is therefore already correct in
both places:

```toml
[[profile]]
name = "work"
upstream = "http://proxy.example.com:8080"
```

Two things make it hold up in practice:

- **The answer is cached** for `decision_ttl` seconds (30 by default), so a page
  that opens forty connections probes once.
- **A failed connection re-decides.** If the chosen upstream stops working —
  you unplugged, the proxy went down, it refused a `CONNECT` — proxyhop puts it
  in a cooldown and retries that same request on the next candidate. The app
  sees one slightly slow request, not an error.

When a probe alone is ambiguous, add conditions. All of them must hold:

```toml
[[profile]]
name = "campus"
upstream = "http://proxy01.campus.example.ac.jp:8080"
dns_suffix = ["campus.example.ac.jp"]   # DHCP-assigned DNS suffix
gateway = ["10.0.0.1"]               # default gateway
resolves = ["intranet.campus.example"]  # split-horizon DNS / VPN is up
```

## Install

Go 1.26 or newer. A single static binary.

```bash
go install github.com/MayugeStudio/proxyhop/cmd/proxyhop@latest
```

Or build from a clone:

```bash
git clone https://github.com/MayugeStudio/proxyhop
cd proxyhop
go build -o bin/proxyhop ./cmd/proxyhop
```

On Windows the installer below builds both binaries for you.

## Quick start

```bash
proxyhop init                 # writes a starter config
$EDITOR ~/.config/proxyhop/proxyhop.toml
proxyhop probe                # shows which profile wins here, and why
proxyhop run -v               # serve in the foreground
```

`probe` is the command to reach for when something looks wrong. It evaluates
every condition and prints each one:

```
config   /home/you/.config/proxyhop/proxyhop.toml
listen   127.0.0.1:3128

   hq  (proxy.hq.example.com:3128)
     FAIL  proxy.hq.example.com:3128 did not answer
-> campus  (proxy01.campus.example.ac.jp:8080)
     pass  eng.campus.example.ac.jp under campus.example.ac.jp
     pass  proxy01.campus.example.ac.jp:8080 answered

chosen   campus -> proxy01.campus.example.ac.jp:8080 (...)
```

Then point your tools at it, once and for all:

```bash
eval "$(proxyhop env)"        # prints the export lines; --shell powershell|cmd too
```

Ask a running instance what it is doing:

```bash
proxyhop status
curl -s http://127.0.0.1:3128/status
```

## Configuration

Default location:

| OS | Path |
| --- | --- |
| Linux | `$XDG_CONFIG_HOME/proxyhop/proxyhop.toml`, else `~/.config/proxyhop/proxyhop.toml` |
| macOS | `~/Library/Application Support/proxyhop/proxyhop.toml` |
| Windows | `%APPDATA%\proxyhop\proxyhop.toml` |

Override with `--config` or `PROXYHOP_CONFIG`. With no config file at all,
proxyhop is a plain direct-connect proxy.

### Top level

| Key | Default | Meaning |
| --- | --- | --- |
| `listen` | `"127.0.0.1:3128"` | Listen address. A bare port means loopback. |
| `probe_timeout` | `0.8` | Seconds to wait for an upstream to accept a connection. |
| `connect_timeout` | `10.0` | Seconds to wait when opening a connection. |
| `decision_ttl` | `30.0` | How long a route decision is reused. |
| `failure_cooldown` | `60.0` | How long a failed upstream is skipped. |
| `idle_timeout` | `300.0` | Seconds an idle tunnel is held open. |

The default port is 3128 rather than 8080 on purpose: 8080 is what local
development servers reach for, and a proxy you never think about should not
be the thing occupying it.

### `[[profile]]`

Tried in order; the first whose conditions all hold wins. If none do, proxyhop
goes direct.

| Key | Meaning |
| --- | --- |
| `name` | Label used in logs and `probe`. |
| `upstream` | `"http://host:port"`, `"host:port"`, or `"direct"`. |
| `upstream_password_env` | Name of an environment variable holding the proxy password. |
| `probe` | Probe the upstream. Defaults to true for proxies, false for `direct`. |
| `dns_suffix` | Match if any DNS search domain equals or sits under one of these. |
| `gateway` | Match if the IPv4 default gateway is one of these. |
| `resolves` | Match if all of these hostnames resolve. |

A `direct` profile is how you say "here, use no proxy, and do not even try":

```toml
[[profile]]
name = "home"
upstream = "direct"
gateway = ["192.168.1.1"]
```

### Credentials

Keep the password out of the config file:

```toml
[[profile]]
name = "corp"
upstream = "http://alice@proxy.corp.example:3128"
upstream_password_env = "PROXYHOP_CORP_PASSWORD"
```

proxyhop sends it as `Proxy-Authorization: Basic`, which is what the upstream
expects — but note that Basic means the credentials are recoverable by anything
that can read the hop between proxyhop and the upstream. That hop is usually
your own LAN. Only NTLM/Kerberos avoid this, and proxyhop does not implement
them; if your proxy requires them, use [px](https://github.com/genotrance/px)
as proxyhop's upstream.

### `[routing]`

| Key | Default | Meaning |
| --- | --- | --- |
| `direct_hosts` | `localhost`, `127.0.0.1`, `::1`, `*.local`, `*.localhost` | Never proxied, wherever you are. |
| `upstream_hosts` | none | Always sent to the first proxy profile, even when the decision is direct. |

Patterns are matched case-insensitively. `*.corp.example` is a glob and does not
match the bare `corp.example`; `.corp.example` matches the domain and everything
under it.

## Running it at login

### Windows

```powershell
.\install\windows\install-startup.ps1
```

Builds `proxyhop.exe` (for the terminal) and `proxyhopw.exe` (built with
`-H=windowsgui`, so no console window) into `%LOCALAPPDATA%\Programs\proxyhop`,
puts a shortcut to `proxyhopw.exe` in your Startup folder — no elevation —
starts it straight away, and sets `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` for your user. Sign out and
back in afterwards so that Explorer-launched apps inherit them; this is the one
and only time you need to.

A windowless process has nowhere to print, so the shortcut passes
`--log-file %LOCALAPPDATA%\proxyhop\proxyhop.log`. If proxyhop is not answering,
look there first. A missing config file is not fatal: proxyhop logs a warning
and sends everything direct.

The installer also adds `%LOCALAPPDATA%\Programs\proxyhop` to your user PATH,
so `proxyhop init`, `proxyhop probe` and `proxyhop status` work in any terminal
opened afterwards.

### After changing the config

proxyhop reads its config once, at startup. After `proxyhop init` or any edit,
check the result and then restart the running instance:

```powershell
proxyhop probe                       # does the new config choose what you expect?
Stop-Process -Name proxyhopw
Start-Process "$([Environment]::GetFolderPath('Startup'))\proxyhop.lnk"
proxyhop status                      # "config" should now name your file
```

On Linux, `systemctl --user restart proxyhop`; on macOS,
`launchctl kickstart -k gui/$(id -u)/io.github.proxyhop`.

### If proxyhop stops, every proxied app stops

`HTTP_PROXY` and `HTTPS_PROXY` point every tool at `127.0.0.1:3128`. While
nothing listens there, those tools do not fall back to a direct connection;
they fail. Claude Code, Codex, git, npm, pip and the like all go offline
together, which is the telltale sign.

1. `proxyhop status`. If it answers, proxyhop is fine and the problem is
   upstream; run `proxyhop probe`.
2. If nothing answers, read `%LOCALAPPDATA%\proxyhop\proxyhop.log` for the reason,
   then start it again with the `Start-Process` line above.
3. To get back online while you investigate, bypass proxyhop in one shell:
   `Remove-Item Env:HTTP_PROXY, Env:HTTPS_PROXY` (PowerShell) or
   `unset HTTP_PROXY HTTPS_PROXY` (bash).
4. To take proxyhop out of the picture entirely, run
   `.\install\windows\install-startup.ps1 -Uninstall`, which also clears the
   variables, and sign out and back in.

Remove it with `.\install\windows\install-startup.ps1 -Uninstall`.

A Startup shortcut rather than a scheduled task, because the shortcut runs in
your ordinary interactive logon session and inherits the same environment every
other app of yours does. A scheduled task runs in a context of the scheduler's
making, and when it declines to run there is nothing to inspect unless the Task
Scheduler operational log has been enabled, which takes an administrator.
If you want automatic restart on crash, point a scheduled task at
`proxyhopw.exe` with the same arguments.

### Linux

```bash
mkdir -p ~/.config/systemd/user
cp install/systemd/proxyhop.service ~/.config/systemd/user/
systemctl --user enable --now proxyhop
```

### macOS

```bash
cp install/launchd/io.github.proxyhop.plist ~/Library/LaunchAgents/
# edit the path in the plist to match `which proxyhop`
launchctl load -w ~/Library/LaunchAgents/io.github.proxyhop.plist
```

## What proxyhop does not do

Being explicit about this, because a proxy is exactly the kind of thing you
should not have to guess about:

- **It never terminates TLS.** `CONNECT` tunnels are relayed byte for byte.
  proxyhop has no certificate, generates none, and cannot see inside your HTTPS.
  If your network does TLS inspection, you still have to trust that CA — see
  below.
- **No PAC or WPAD.** Many tools (anything built on Rust's `reqwest`, Go's
  `net/http`, most CLI tools) ignore PAC files entirely, which is part of why
  environment variables are the lowest common denominator worth targeting.
- **No SOCKS,** upstream or downstream.
- **Plain HTTP connections are not kept alive.** proxyhop adds
  `Connection: close` to proxied plain-HTTP requests, so each one is its own
  connection. `CONNECT` tunnels — i.e. all HTTPS — are unaffected. In 2026 this
  costs approximately nothing.
- **It is not a security boundary.** It binds to loopback by default; if you
  change `listen` to a routable address, you have built an open proxy. Don't.

### If your network inspects TLS

A proxy that rewrites certificates breaks any client that does not trust its
CA — and tools that bundle their own root store (again, Rust's `reqwest`)
ignore the OS trust store, so installing the CA system-wide is not always
enough. proxyhop cannot fix this and does not try. Your options are to have the
host exempted from inspection, or to trust the CA, which means accepting that
the inspecting middlebox can read that traffic.

## Troubleshooting

| Symptom | Try |
| --- | --- |
| Works in the terminal, not in a GUI app | The app was launched before the variables were set. Set them for the user and sign out and back in. |
| Every app that uses the proxy is offline at once | proxyhop is not running. See [If proxyhop stops](#if-proxyhop-stops-every-proxied-app-stops). |
| `proxyhop status` says nothing answers | `proxyhop run` is not going, or something else holds the port. On Windows, read `%LOCALAPPDATA%\proxyhop\proxyhop.log`. |
| A config change has no effect | The running instance read the old file. Restart it; see [After changing the config](#after-changing-the-config). |
| `proxyhop` is not recognized (Windows) | Open a new terminal after installing; the installer adds it to the user PATH. |
| The wrong profile is chosen | `proxyhop probe` — it prints every condition and its result. |
| Everything is direct when it should not be | Raise `probe_timeout`; a slow DNS lookup for the proxy's own name can exceed it. |
| A host should bypass the proxy | Add it to `routing.direct_hosts`. |
| Certificate errors through the proxy | Your network is inspecting TLS. See above. |

## Development

```bash
go vet ./...
go test ./...
```

The tests stand up a fake upstream proxy, a fake origin server and a real
proxyhop on loopback, so they cover the actual socket paths — including the
failover that happens when an upstream accepts a connection and then refuses
the tunnel.

## License

MIT
