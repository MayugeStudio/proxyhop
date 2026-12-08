# proxyhop

ネットワークを移動するノートPC向けのローカルプロキシです。学内・社内プロキシに
届くときはそれを使い、届かないときは直結します。

`HTTP_PROXY` / `HTTPS_PROXY` を proxyhop に向けるのは一度だけ。あとは変更不要です。

[English README](README.md)

## 仕組み

```
app ──HTTPS_PROXY──> proxyhop (127.0.0.1:3128) ──┬─> 上流プロキシ ──> internet
                                                 └─> 直結 ──────────> internet
```

- proxyhop は上流プロキシにTCP接続できるかを確かめます。できればそのネットワークに
  いるので上流を使い、できなければ直結します。
- 判定結果は30秒キャッシュされます（`decision_ttl`）。通信が続いている間は
  切れる前に裏で確認し直すので、確認のせいで通信が待たされることはありません。
- 上流経由の接続が失敗したら、その上流を60秒間スキップし（`failure_cooldown`）、
  同じリクエストを次の候補で再試行します。アプリからは「少し遅いリクエスト」に
  見えるだけで、エラーにはなりません。
- TCPの確認だけで足りないときは、条件（DNSサフィックス、ゲートウェイ、名前解決
  できるホスト）を追加できます。

## インストール

### Windows

Go 1.26以降が必要です。

```powershell
git clone https://github.com/MayugeStudio/proxyhop
cd proxyhop
.\install\windows\install-startup.ps1
```

インストーラがやること:

1. `proxyhop.exe`（ターミナル用）と `proxyhopw.exe`（コンソール窓なし、常駐用）を
   `%LOCALAPPDATA%\Programs\proxyhop` にビルド
2. そのフォルダをユーザーのPATHに追加
3. スタートアップにショートカットを追加（サインイン時に自動起動）
4. proxyhop をすぐに起動
5. `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` をユーザー環境変数に設定

最後に **一度だけサインアウトして入り直してください。** これで全アプリが環境変数を
読み込みます。

ログは `%LOCALAPPDATA%\proxyhop\proxyhop.log` に出ます。

アンインストール（環境変数も消えます）:

```powershell
.\install\windows\install-startup.ps1 -Uninstall
```

### macOS

Go 1.26以降が必要です。

1. ビルドして入れる:

   ```bash
   go install github.com/MayugeStudio/proxyhop/cmd/proxyhop@latest
   ```

   `$(go env GOPATH)/bin`（ふつうは `~/go/bin`）に入ります。そのフォルダが
   PATH に無ければ足してください。

2. launchd でログイン時に起動するようにする:

   ```bash
   git clone https://github.com/MayugeStudio/proxyhop
   cd proxyhop
   sed "s#/usr/local/bin/proxyhop#$(which proxyhop)#" install/launchd/io.github.proxyhop.plist \
     > ~/Library/LaunchAgents/io.github.proxyhop.plist
   launchctl load -w ~/Library/LaunchAgents/io.github.proxyhop.plist
   proxyhop status
   ```

   proxyhop が止まっても、launchd が起動し直します。ログは `/tmp/proxyhop.log`
   に出ます。macOS を再起動すると消えます。

3. ターミナルのアプリを proxyhop に向ける:

   ```bash
   echo 'eval "$(proxyhop env)"' >> ~/.zshrc
   ```

   新しいターミナルを開くと反映されます。

4. デスクトップアプリを proxyhop に向ける。macOS では、Dock や Finder から
   開いたアプリは `~/.zshrc` を読みません。また、ブラウザーや Slack などの
   Electron アプリの多くは、`HTTP_PROXY` ではなくシステムのプロキシ設定を
   見ます。そのため、システムのプロキシ設定も proxyhop に向けます:

   ```bash
   networksetup -setwebproxy Wi-Fi 127.0.0.1 3128
   networksetup -setsecurewebproxy Wi-Fi 127.0.0.1 3128
   ```

   この設定はネットワークサービスごとです。有線LANも使うなら、
   `networksetup -listallnetworkservices` で名前を調べ、同じコマンドを実行して
   ください。システム設定 → ネットワーク →（サービス）→ 詳細 → プロキシ でも
   設定できます。システムのプロキシ設定を見ないアプリは、これでも直結のままです。

アンインストール:

```bash
launchctl unload -w ~/Library/LaunchAgents/io.github.proxyhop.plist
rm ~/Library/LaunchAgents/io.github.proxyhop.plist
networksetup -setwebproxystate Wi-Fi off
networksetup -setsecurewebproxystate Wi-Fi off
rm "$(which proxyhop)"
```

最後に、`~/.zshrc` から `eval "$(proxyhop env)"` の行を消してください。

### Linux

```bash
go install github.com/MayugeStudio/proxyhop/cmd/proxyhop@latest
```

systemd でログイン時に起動する設定:

```bash
mkdir -p ~/.config/systemd/user
cp install/systemd/proxyhop.service ~/.config/systemd/user/
systemctl --user enable --now proxyhop
```

シェルを proxyhop に向ける:

```bash
eval "$(proxyhop env)"
```

## プロキシを設定する

設定ファイルが無いと、proxyhop はすべて直結します。上流プロキシを使うには:

1. 設定ファイルを作る:

   ```bash
   proxyhop init
   ```

2. 開いてプロキシのアドレスを書く:

   ```toml
   [[profile]]
   name = "work"
   upstream = "http://proxy.example.com:8080"
   ```

3. 今いるネットワークで何が選ばれるか確認する:

   ```bash
   proxyhop probe
   ```

   ```
   -> work  (proxy.example.com:8080)
        pass  proxy.example.com:8080 answered

   chosen   work -> proxy.example.com:8080 (...)
   ```

4. proxyhop を再起動する。設定は起動時にしか読みません。

   ```bash
   proxyhop restart
   ```

   Linux / macOS でサービスとして入れた場合は、サービスマネージャ側で再起動して
   ください。そうしないとサービスマネージャが proxyhop の状態を見失います。

   ```bash
   systemctl --user restart proxyhop                       # Linux
   launchctl kickstart -k gui/$(id -u)/io.github.proxyhop  # macOS
   ```

5. 設定ファイルが読み込まれたか確認する:

   ```bash
   proxyhop status
   ```

## コマンド

| コマンド | 内容 |
| --- | --- |
| `proxyhop init` | 設定ファイルの雛形を作る。 |
| `proxyhop probe` | ここでどのプロファイルが選ばれるか、理由つきで表示する。 |
| `proxyhop status` | 動いている proxyhop の経路と通信カウンタを表示する。 |
| `proxyhop start` | ウィンドウなしでバックグラウンド起動する。すでに動いていれば何もしない。ログは `%LOCALAPPDATA%\proxyhop\proxyhop.log`（Windows）、`~/.cache/proxyhop/proxyhop.log`（Linux）、`~/Library/Caches/proxyhop/proxyhop.log`（macOS）。 |
| `proxyhop stop` | 動いている proxyhop を止める。 |
| `proxyhop restart` | 止めてから起動し直す。設定を書き換えたらこれ。 |
| `proxyhop run` | フォアグラウンドで起動する。`-v` で全接続をログ、`--log-file` でファイルに出力。 |
| `proxyhop env` | `HTTP_PROXY` などを設定する行を出力する。`--shell posix\|powershell\|cmd`。 |

## 動いているか確認する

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

| 項目 | 意味 |
| --- | --- |
| `upstream`, `reason` | 今どこに送っているか、その理由。 |
| `config` | 使っている設定ファイル。`null` なら設定なしで、すべて直結。 |
| `uptime_seconds` | 起動してからの秒数。思ったより小さければ再起動しています。 |
| `connections.active` | 今中継しているリクエスト数。 |
| `connections.total` | 起動してから扱ったリクエスト数。アプリを使うと増えるなら、通信は proxyhop を通っています。 |
| `connections.direct` / `via_upstream` | 成功したリクエスト数（経路別）。 |
| `connections.failed` | 接続できなかったリクエスト数。 |
| `connections.failovers` | 上流が失敗して次の候補で再試行した回数。 |
| `last_failure` | 直近の失敗。 |

まったく応答がなければ、proxyhop は動いていません。次の節を見てください。

## 全アプリが一斉につながらなくなったら

Claude Code、Codex、git、npm などがまとめて切れたら、proxyhop が止まっている
可能性が高いです。`HTTPS_PROXY` を使うアプリは、直結に切り替えてはくれません。

1. `proxyhop status` を実行する。
   - 応答あり: proxyhop は正常です。`proxyhop probe` で上流を確認してください。
   - 応答なし（Windows）: `%LOCALAPPDATA%\proxyhop\proxyhop.log` を読み、
     `proxyhop start` で起動し直します。
   - 応答なし（macOS）: `/tmp/proxyhop.log` を読み、
     `launchctl kickstart -k gui/$(id -u)/io.github.proxyhop` で起動し直します。
2. 調べている間だけつなぎたいなら、そのシェルだけ proxyhop を迂回する:
   - PowerShell: `Remove-Item Env:HTTP_PROXY, Env:HTTPS_PROXY`
   - bash: `unset HTTP_PROXY HTTPS_PROXY`

   macOS のデスクトップアプリは、システムのプロキシ設定も切る必要があります:
   `networksetup -setwebproxystate Wi-Fi off` と
   `networksetup -setsecurewebproxystate Wi-Fi off`。
3. proxyhop を完全に外すなら、アンインストールしてサインアウト・サインインする。

## 設定

### 場所

| OS | パス |
| --- | --- |
| Windows | `%APPDATA%\proxyhop\proxyhop.toml` |
| macOS | `~/Library/Application Support/proxyhop/proxyhop.toml` |
| Linux | `$XDG_CONFIG_HOME/proxyhop/proxyhop.toml` または `~/.config/proxyhop/proxyhop.toml` |

`--config <path>` か環境変数 `PROXYHOP_CONFIG` で変更できます。

### 例

```toml
listen = "127.0.0.1:3128"

# プロファイルは上から順に試し、条件をすべて満たした最初のものを使う。
# どれも満たさなければ直結。

[[profile]]
name = "office"
upstream = "http://proxy.office.example:8080"

[[profile]]
name = "campus"
upstream = "http://proxy01.campus.example.ac.jp:8080"
dns_suffix = ["campus.example.ac.jp"]   # DNSサフィックスも一致したときだけ

[[profile]]
name = "client"
upstream = "http://alice@proxy.client.example:3128"
upstream_password_env = "PROXYHOP_CLIENT_PASSWORD"   # パスワードはこの環境変数から

[routing]
direct_hosts = ["localhost", "127.0.0.1", "::1", "*.local", ".intranet.example"]
```

### トップレベルのキー

| キー | 既定値 | 意味 |
| --- | --- | --- |
| `listen` | `"127.0.0.1:3128"` | 待ち受けアドレス。 |
| `probe_timeout` | `0.8` | 上流の確認で待つ秒数。 |
| `connect_timeout` | `10` | 接続を開くときに待つ秒数。 |
| `decision_ttl` | `30` | 判定結果を使い回す秒数。 |
| `failure_cooldown` | `60` | 失敗した上流をスキップする秒数。 |
| `idle_timeout` | `300` | 無通信の接続を閉じるまでの秒数。 |

### `[[profile]]` のキー

| キー | 意味 |
| --- | --- |
| `name` | ログや `probe` に出る名前。 |
| `upstream` | `"http://host:port"`、`"host:port"`、または `"direct"`。 |
| `upstream_password_env` | プロキシのパスワードを入れた環境変数の名前。 |
| `probe` | 上流にTCP接続して確認するか。既定は `true`（`direct` なら `false`）。 |
| `dns_suffix` | DNS検索ドメインがこのドメインかその配下なら合格。 |
| `gateway` | IPv4のデフォルトゲートウェイがこのどれかなら合格。 |
| `resolves` | これらのホスト名がすべて名前解決できれば合格。 |

プロファイル内の条件はすべて満たす必要があります。条件つきの `direct` プロファイルは
「このネットワークではプロキシを使わない」という意味になります:

```toml
[[profile]]
name = "home"
upstream = "direct"
gateway = ["192.168.1.1"]
```

### `[routing]` のキー

| キー | 既定値 | 意味 |
| --- | --- | --- |
| `direct_hosts` | `localhost`, `127.0.0.1`, `::1`, `*.local`, `*.localhost` | 常に直結するホスト。 |
| `upstream_hosts` | なし | 判定が直結でも、常に最初のプロキシプロファイルに送るホスト。 |

`*.example.com` はサブドメインだけに一致します。`.example.com` は `example.com`
自体とそのサブドメインすべてに一致します。

### プロキシのパスワード

proxyhop はパスワードを `Proxy-Authorization: Basic` で送ります。プロキシとの間の
通信を読める人には、パスワードも読めます。NTLM と Kerberos には対応していません。
必要な場合は [px](https://github.com/genotrance/px) を動かし、それを proxyhop の
上流にしてください。

## 制限事項

- **TLSは終端しません。** HTTPSはそのまま中継します。ネットワークがTLSを検査して
  いる場合は、そのCA証明書を信頼する必要があります（Rustの `reqwest` 製のツールなど、
  OSの証明書ストアを見ないものもあります）。
- **PAC / WPAD には対応しません。** 多くのCLIツールはPACを無視するので、環境変数を
  対象にしています。
- **SOCKSは扱いません。**
- **平文HTTPはkeep-aliveしません。** 平文HTTPは1リクエストごとに新しい接続を
  使います。HTTPSには影響しません。
- **セキュリティ境界ではありません。** `listen` は `127.0.0.1` のままにしてください。
  他のアドレスにするとオープンプロキシになります。

## トラブルシューティング

| 症状 | 対処 |
| --- | --- |
| 全アプリが一斉につながらない | proxyhop が止まっています。[全アプリが一斉につながらなくなったら](#全アプリが一斉につながらなくなったら) を参照。 |
| ターミナルでは動くのにGUIアプリでは動かない | Windows: 環境変数を設定する前に起動したアプリです。サインアウトして入り直してください。macOS: GUIアプリは `~/.zshrc` を読みません。システムのプロキシ設定をしてください（[macOS のインストール](#macos) の手順4）。 |
| 設定を変えても反映されない | `proxyhop restart` を実行してください。 |
| アプリが「プロキシがトンネルを拒否した」と言い、認証情報の確認を勧めてくる（Claude Code なら `ERR_PROXY_TUNNEL`） | `proxyhop status` を実行してください。設定ファイルやプロファイルがないと警告が出たら、proxyhop は直結しようとしていて、このネットワークがそれを止めています。[プロキシを設定する](#プロキシを設定する) へ。 |
| `proxyhop` が見つからない（Windows） | 新しいターミナルを開いてください。PATHには追加済みですが、開いていたターミナルには反映されません。 |
| 違うプロファイルが選ばれる | `proxyhop probe` を実行してください。全条件と結果を表示します。 |
| プロキシのあるネットワークでも直結になる | `probe_timeout` を増やしてください。 |
| プロキシを通したくないホストがある | `routing.direct_hosts` に追加してください。 |
| 証明書エラーが出る | ネットワークがTLSを検査しています。[制限事項](#制限事項) を参照。 |

## 開発

```bash
go vet ./...
go test ./...
```

テストはループバック上で、本物の proxyhop を偽の上流プロキシやサーバーに
つないで動かします。

## ライセンス

MIT
