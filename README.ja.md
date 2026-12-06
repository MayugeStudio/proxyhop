# proxyhop

学内・社内プロキシが到達可能かを接続ごとに自分で確かめ、届かない場所では直結する
ローカルプロキシ。

`HTTPS_PROXY` を proxyhop に向けるのは一度だけ。あとは二度と触りません。

[English README](README.md)

## 何を解決するのか

ノートPCは職場ではプロキシが必須で、自宅では使ってはいけない。結果としてこうなります。

- 移動するたびに環境変数を書き換える
- シェルのプロファイルを2つ用意して、どっちを読んだか覚えておく
- 諦めてテザリングする

Windowsではこれがさらに厄介です。環境変数はプロセス起動時に継承されるので、シェルで
書き換えた値はスタートメニューから起動したアプリには届きません。「ターミナルでは動く
のにGUIアプリでは動かない」が日常的に起きます。

そもそも環境変数を切り替えるのは解決すべき層が間違っています。proxyhop は切り替えを
不要にします。

## どう判定するか

proxyhop は `127.0.0.1:3128` で待ち受け、「いま使うべき上流はどれか」という状態を1つ
だけ持ちます。

```
                  ┌──────────────┐    上流は生きている?
app ──HTTPS_PROXY─┤   proxyhop   ├──── yes ──> 社内プロキシ ──> internet
   (変更しない)   └──────────────┘──── no  ──> 直結 ──────────> internet
```

主たる判定材料は、いちばん直接的な問いです。**上流プロキシはTCP接続を受けるか?**
社内プロキシはそのネットワークの内側からしか到達できないので、この1回のプローブが
「自分はいまどこにいるのか」の答えになります。ネットワークの情報を事前に教える必要が
ありません。

だから上流アドレスだけのプロファイルが、両方の場所で既に正解です。

```toml
[[profile]]
name = "work"
upstream = "http://proxy.example.com:8080"
```

実用に耐えさせているのは次の2点です。

- **判定結果はキャッシュされる**（`decision_ttl`、既定30秒）。40本の接続を張るページ
  でもプローブは1回です。
- **接続が失敗したら再判定する。** 選んだ上流が使えなくなったら（LANを抜いた、プロキシ
  が落ちた、`CONNECT` を拒否された）、その上流をクールダウンに入れて、**同じリクエスト
  を次の候補で再試行します**。アプリ側から見えるのは「少し遅い1リクエスト」だけで、
  エラーにはなりません。

プローブだけでは区別できない場合は条件を足します。条件は全部満たす必要があります。

```toml
[[profile]]
name = "campus"
upstream = "http://proxy01.campus.example.ac.jp:8080"
dns_suffix = ["campus.example.ac.jp"]   # DHCPが配るDNSサフィックス
gateway = ["10.0.0.1"]               # デフォルトゲートウェイ
resolves = ["intranet.campus.example"]  # 内部DNS / VPNが上がっている
```

## インストール

Go 1.26以降。単一のバイナリです。

```bash
go install github.com/MayugeStudio/proxyhop/cmd/proxyhop@latest
```

Windowsでは下のインストーラが両方のバイナリをビルドします。

## 使い方

```bash
proxyhop init                 # 設定ファイルの雛形を書く
proxyhop probe                # ここではどのプロファイルが選ばれるか、理由つきで表示
proxyhop run -v               # フォアグラウンドで起動
```

おかしいと思ったら `probe` です。全条件を評価して1つずつ表示します。

```
   hq  (proxy.hq.example.com:3128)
     FAIL  proxy.hq.example.com:3128 did not answer
-> campus  (proxy01.campus.example.ac.jp:8080)
     pass  eng.campus.example.ac.jp under campus.example.ac.jp
     pass  proxy01.campus.example.ac.jp:8080 answered
```

ツール側を向けるのは一度だけ。

```powershell
proxyhop env                  # PowerShell用の行を出力（--shell posix|cmd も可）
```

動いているインスタンスの状態を聞く:

```bash
proxyhop status
```

## 設定ファイル

既定の場所:

| OS | パス |
| --- | --- |
| Windows | `%APPDATA%\proxyhop\proxyhop.toml` |
| macOS | `~/Library/Application Support/proxyhop/proxyhop.toml` |
| Linux | `$XDG_CONFIG_HOME/proxyhop/proxyhop.toml`、なければ `~/.config/proxyhop/proxyhop.toml` |

`--config` か `PROXYHOP_CONFIG` で上書きできます。設定ファイルが無い場合、proxyhop は
単なる直結プロキシとして動きます。

既定ポートを8080ではなく3128にしているのは意図的です。8080はローカルの開発サーバが
使いたがるポートで、普段意識しないプロキシがそこを占有すべきではないからです。

項目の一覧は[英語版README](README.md#configuration)を参照してください。`[[profile]]`
で使えるキーは `name` / `upstream` / `upstream_password_env` / `probe` /
`dns_suffix` / `gateway` / `resolves`、`[routing]` では `direct_hosts` と
`upstream_hosts` です。

### 認証が必要なプロキシ

パスワードは設定ファイルに書かず、環境変数名で指定します。

```toml
[[profile]]
name = "corp"
upstream = "http://alice@proxy.corp.example:3128"
upstream_password_env = "PROXYHOP_CORP_PASSWORD"
```

`Proxy-Authorization: Basic` で送ります。Basic なので、proxyhop と上流の間の経路を
読める相手には資格情報が復元できる点は理解して使ってください（その経路は通常は自分の
LANです）。これを避けられるのは NTLM/Kerberos だけで、proxyhop は実装していません。
必要な場合は [px](https://github.com/genotrance/px) を proxyhop の上流に置いてください。

## ログイン時に自動起動

### Windows

```powershell
.\install\windows\install-startup.ps1
```

`proxyhop.exe`（ターミナル用）と `proxyhopw.exe`（`-H=windowsgui` でビルドした
コンソール窓なし版）を `%LOCALAPPDATA%\Programs\proxyhop` にビルドし、スタートアップ
フォルダに `proxyhopw.exe` のショートカットを置き（昇格なし）、その場で起動し、
`HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` をユーザー環境変数に設定します。**その後
サインアウトして入り直してください。** Explorer経由で起動するアプリに継承させるために
必要で、これが必要になるのはこの1回だけです。

窓なしのプロセスには出力先がないので、ショートカットは
`--log-file %LOCALAPPDATA%\proxyhop\proxyhop.log` を渡します。proxyhop が応答しない
ときはまずここを見てください。設定ファイルが無くても落ちません。警告をログに出して
全部直結で動きます。

インストーラは `%LOCALAPPDATA%\Programs\proxyhop` をユーザーのPATHにも追加します。
以後に開いたターミナルなら `proxyhop init` / `proxyhop probe` / `proxyhop status`
がそのまま使えます。

### 設定を変えたら

proxyhop は設定ファイルを起動時に1回だけ読みます。`proxyhop init` や編集のあとは、
結果を確かめてから動いているインスタンスを再起動してください。

```powershell
proxyhop probe                       # 新しい設定で期待どおりのプロファイルが選ばれるか
Stop-Process -Name proxyhopw
Start-Process "$([Environment]::GetFolderPath('Startup'))\proxyhop.lnk"
proxyhop status                      # "config" に設定ファイルのパスが出ていればOK
```

Linuxでは `systemctl --user restart proxyhop`、macOSでは
`launchctl kickstart -k gui/$(id -u)/io.github.proxyhop`。

### proxyhop が止まると、プロキシを使うアプリが全部止まる

`HTTP_PROXY` / `HTTPS_PROXY` はすべてのツールを `127.0.0.1:3128` に向けています。
そこで誰も待ち受けていないとき、ツールは直結に切り替えたりせず、単に失敗します。
Claude Code、Codex、git、npm、pip などが一斉にオフラインになったら、これが原因です。

1. `proxyhop status`。応答があれば proxyhop は正常で、問題は上流側です。
   `proxyhop probe` を見てください。
2. 応答がなければ `%LOCALAPPDATA%\proxyhop\proxyhop.log` で理由を確認し、上の
   `Start-Process` の行で起動し直します。
3. 調べている間だけ繋ぎたいなら、そのシェルだけ proxyhop を迂回します。
   PowerShellなら `Remove-Item Env:HTTP_PROXY, Env:HTTPS_PROXY`、bashなら
   `unset HTTP_PROXY HTTPS_PROXY`。
4. proxyhop を完全に外すなら `.\install\windows\install-startup.ps1 -Uninstall`。
   環境変数も消えるので、そのあとサインアウトして入り直してください。

削除は `.\install\windows\install-startup.ps1 -Uninstall`。

タスクスケジューラではなくショートカットを既定にしているのは、ショートカットが通常の
対話ログオンセッションで起動し、他のアプリと同じ環境を継承するからです。クラッシュ時の
自動再起動が欲しい場合は、同じ引数で `proxyhopw.exe` を起動するタスクを作ってください。

### Linux / macOS

`install/systemd/proxyhop.service`（systemdユーザーユニット）と
`install/launchd/io.github.proxyhop.plist` を同梱しています。

## やらないこと

プロキシは挙動を推測させてはいけない類のものなので、明示します。

- **TLSを終端しません。** `CONNECT` のトンネルはバイト単位で中継するだけです。proxyhop
  は証明書を持たず、生成もせず、HTTPSの中身を見られません。
- **PAC / WPAD には対応しません。** Rustの `reqwest` やGoの `net/http` で作られた
  ツールの多くはPACを完全に無視します。環境変数が最大公約数である理由がこれです。
- **SOCKSは扱いません**（上流・下流とも）。
- **平文HTTPはkeep-aliveしません。** 中継する平文HTTPリクエストには
  `Connection: close` を付けるので、1リクエストごとに接続が立ちます。`CONNECT`
  トンネル（つまりHTTPS全部）は影響を受けません。
- **セキュリティ境界ではありません。** 既定ではループバックにのみ bind します。
  `listen` を外から届くアドレスに変えると、それはオープンプロキシです。やめましょう。

### ネットワークがTLSを覗いている場合

証明書を差し替えるプロキシは、そのCAを信頼していないクライアントを全部壊します。さらに
独自のルート証明書束を同梱するツール（これもRustの `reqwest`）はOSの証明書ストアを
見ないので、CAをシステムに入れるだけでは足りないことがあります。proxyhop はこれを
解決できませんし、しようともしません。選択肢は「そのホストを検査対象から除外して
もらう」か「CAを信頼する（＝その通信を検査装置に読まれることを受け入れる）」です。

## 開発

```bash
go vet ./...
go test ./...
```

テストはループバック上に偽の上流プロキシ、偽のオリジンサーバ、本物の proxyhop を立てて
実際のソケット経路を通します。上流がTCP接続は受けるのにトンネルを拒否したときの
フェイルオーバーも含めて検証しています。

## ライセンス

MIT
