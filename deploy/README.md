# 本番（suwako /srv/compose/yabu-me）への適用案

`*.diff` は、2026-12-02 時点の本番ファイルに対する差分です（`patch -p1` で当てられる形。2 つの compose の差分は、どちらを先に当てても通ります）。
設計の背景は `docs/design-v2.md` を参照してください。D7（router と bot の pidns）と D5（compact）はこの変更に含めていません。

| ファイル | 中身 |
|---|---|
| `compose-exporter.diff` | strfry-exporter を v2 に置き換える（namespace を共有しない、DB は読み取り専用、internal_network のみ）。relay には触れない。 |
| `compose-relay-metrics-block.diff` | relay の Traefik ルーターのルールに `!Path(`/metrics`)` を足し、外から来た `/metrics` を relay に渡さない（njump に落ちて 404）。**ラベルの変更なので relay の作り直しが要る。strfry 1.1.3 への入れ替えと同時に当てる**（下の「段階 2」）。 |
| `prometheus.yaml.diff` | job "strfry-relay" のスクレイプ先を relay 本体（`strfry-relay:7777`）に変え、`nostr_events_total` は kind の許可リストだけ残す。新しく job "strfry-exporter"（`strfry-exporter:9777`）を足す。 |
| `optional/strfry-kind-rules.yaml` | （任意）drop する kind の合計も残したい場合の recording rule。下の「kind の合計も残したい場合」を参照。 |

## 前提: strfry のビルドと LMDB の ABI

- relay は **strfry 1.1.3 のタグをソースから、今と同じ `custom.Dockerfile`（Debian bookworm、glibc、liblmdb0 0.9.24 相当）でビルドしたもの**に替える見込み（今は 1.1.2-148-g4cd3cf6、同じビルド方法）。**公式の Alpine（musl）イメージは使わない。**
- exporter は lock.mdb の配置を次のように決め打ちしています。
  - x86_64（amd64）、glibc の `pthread_mutex_t` は 40 バイト。txnid は 48、リーダー数は 56、リーダースロットは 128 バイト目から 64 バイトずつ（arm64 は 48 バイトの mutex で 56/64/192）。
  - `mtb_format` は `0x10001`。
  - 2 つの mutex の glibc `__kind` は `0x90`（robust かつ process-shared）。
  - ヘッダーとスロットの詰め物（padding）はゼロ。
- exporter は上の点（format の値、mutex の `__kind`、padding、ヘッダーとスロットの整合）を毎回確かめます。**不一致を見つけたら `strfry_exporter_collect_success{collector="lock"}=0` にし、その collector の値は出しません（欠測にする）。** ただし、これは検査で見つかる不一致を欠測にするだけで、どんな ABI の違いでも見分けられるわけではありません。たまたまこの検査をすべて満たす別のビルドなら、値を読み違えることがありえます。だからこそ、strfry のビルドは上の前提（custom.Dockerfile、Debian の glibc）から変えないでください。変えるときは、この exporter の前提も見直してください。
- data.mdb の meta（`collector="meta"`）はデータ形式 1（64 ビット、リトルエンディアン）で libc に依存しません。
- 1.1.3 の relay の `/metrics` は `nostr_client_messages_total`、`nostr_relay_messages_total`、`nostr_events_total` の 3 系列だけです。1.1.3 の `nostr_events_total` は**受け取った時点**で数えます（DB に書けたかどうかではない）。今の master ビルドにある `strfry_write_*`、`strfry_connections_current` などは 1.1.3 にはありません。

## 適用の順序

2 段階に分けます。段階 1 では relay・router・bot を再起動しません。外向きの `/metrics` を閉じるのは段階 2 で、relay を strfry 1.1.3 に入れ替えて作り直すときに一緒に行います（実行するのはオーナーか Fumi）。

### 段階 1: 監視を新しい形に移す（relay は止めない）

```sh
cd /srv/compose/repos/strfry_exporter
git fetch && git checkout <このブランチ、またはマージ後の main>

cd /srv/compose/yabu-me
cp compose.yaml compose.yaml.bak-$(date +%Y%m%d)
cp config/prometheus/prometheus.yaml config/prometheus/prometheus.yaml.bak-$(date +%Y%m%d)
patch -p1 --dry-run < /srv/compose/repos/strfry_exporter/deploy/compose-exporter.diff
patch -p1 --dry-run < /srv/compose/repos/strfry_exporter/deploy/prometheus.yaml.diff
#  ↑ 両方とも通ったら --dry-run を外して当てる（relay のルールの差分はまだ当てない）
docker compose config -q

# 1) exporter を v2 にする（--no-deps: relay には触らない）
docker compose build strfry-exporter
docker compose up -d --no-deps strfry-exporter

# 2) Prometheus を新しい job に切り替える（--web.enable-lifecycle が無効なので作り直す）
docker compose up -d --no-deps --force-recreate prometheus
#    → 「確認 A」
```

### 段階 2: relay を 1.1.3 に入れ替え、同時に外向きの /metrics を閉じる

relay と router・bot は PID 名前空間を共有しています（`pid: service:strfry-relay`）。relay を作り直すと、router と bot は古い relay のコンテナを参照したまま「failed to join PID namespace … is restarting」で戻れなくなることがあります（12/2 08:08 JST に bot が実際にこれで止まった）。必ず次の順序で行ってください。

```sh
cd /srv/compose/yabu-me
# 0. relay のルールの差分を当てる（1.1.3 のイメージの用意は別の手順）
patch -p1 --dry-run < /srv/compose/repos/strfry_exporter/deploy/compose-relay-metrics-block.diff
patch -p1 < /srv/compose/repos/strfry_exporter/deploy/compose-relay-metrics-block.diff
docker compose config -q
# 1. router と bot を先に止める
docker compose stop strfry-router strfry-bot
# 2. relay を作り直して、応答を確かめる
docker compose up -d --no-deps --force-recreate strfry-relay
docker compose ps strfry-relay                       # running
docker compose exec prometheus wget -qO- http://strfry-relay:7777/metrics | head -3
curl -s -H 'Accept: application/nostr+json' https://yabu.me/ | head -c 200
# 3. router と bot を新しい relay に付け直して、動作を確かめる
docker compose up -d --no-deps --force-recreate strfry-router strfry-bot
docker compose ps strfry-router strfry-bot           # どちらも running
docker compose logs --since 2m strfry-router | grep -E 'Connected to|Error connecting' | head
docker compose logs --since 2m strfry-bot | tail -5
#    → 「確認 A」（relay の 3 系列）と「確認 B」
```

exporter v2 は relay と namespace を共有しないので、この間も動き続けます（`up{job="strfry-relay"}` が一時的に 0 になるだけ）。

`compose-relay-metrics-block.diff` は段階 2 の直前まで当てないでください。当てたまま、サービス名を付けずに `docker compose up -d` を実行すると、ラベルが変わった relay が上の順序を守らずに作り直され、router と bot が戻れなくなることがあります。compose の操作には、いつも `--no-deps` とサービス名を付けてください。

### 確認 A（内側。完了条件）

```sh
# relay の /metrics: 1.1.3 では TYPE が 3 つ（今の master ビルドでは 3 つ以上）
docker compose exec prometheus wget -qO- http://strfry-relay:7777/metrics | grep -c '^# TYPE'
docker compose exec prometheus wget -qO- http://strfry-relay:7777/metrics \
  | grep -E '^# TYPE (nostr_client_messages_total|nostr_relay_messages_total|nostr_events_total) counter$' | wc -l   # → 3
# exporter: collect_success が file / meta / lock の 3 つとも 1
docker compose exec prometheus wget -qO- http://strfry-exporter:9777/metrics | grep '^strfry_exporter_collect_success'
# Prometheus: 両方の job が up=1
docker compose exec prometheus wget -qO- 'http://localhost:9090/api/v1/query?query=up{job=~"strfry-.*"}'
# kind ラベルの集合が許可リストの中にあること:
#   (a) 許可リストの外の kind を持つ系列が 1 本もない（result が [] になる）
docker compose exec prometheus wget -qO- 'http://localhost:9090/api/v1/query?query=nostr_events_total{kind!~"0|1|3|4|5|6|7|8|16|40|41|42|1059|1111|1984|9734|9735|10000|10002|30023"}'
#   (b) 実際にある kind の集合（目で見て許可リストの部分集合になっていること）
docker compose exec prometheus wget -qO- 'http://localhost:9090/api/v1/query?query=group by (kind) (nostr_events_total)'
```

完了条件:
- `up{job="strfry-relay"}=1` と `up{job="strfry-exporter"}=1`
- relay の 3 系列がそろっている
- `strfry_exporter_collect_success` が 3 つとも 1
- 許可リストの外の kind を持つ `nostr_events_total` が無い（(a) の result が `[]`）。kind の集合が許可リストの部分集合である
- `strfry_lmdb_file_size_bytes` が `ls -l data/strfry/database/data.mdb` と一致する
- `rate(strfry_lmdb_write_txns_total[5m])` がおよそ 80/s

### 確認 B（外側。段階 2 の後。完了条件）

```sh
# 本文に metrics が無いこと（0 になる）
curl -s -H 'Accept: application/nostr+json' https://yabu.me/metrics | grep -c '^nostr_\|^# TYPE'
curl -s -o /dev/null -w '%{http_code}\n' -H 'Accept: application/nostr+json' https://yabu.me/metrics   # njump の 404 など。200 で metrics の本文なら失敗
# 今までどおりのこと: NIP-11、websocket
curl -s -H 'Accept: application/nostr+json' https://yabu.me/ | head -c 200
```

完了条件:
- 外からの `/metrics` の本文に `nostr_` も `# TYPE` も出てこない
- NIP-11 が返る
- クライアントから websocket でつながる

## 元に戻す

段階 1 だけを戻す場合（relay・router・bot は作り直さない）:

```sh
cd /srv/compose/yabu-me
patch -p1 -R < /srv/compose/repos/strfry_exporter/deploy/prometheus.yaml.diff
patch -p1 -R < /srv/compose/repos/strfry_exporter/deploy/compose-exporter.diff
docker compose config -q
docker compose up -d --no-deps --force-recreate prometheus # 古い job に戻す
# 古い exporter は relay の netns と pidns に入るので、relay が running のときに:
docker compose up -d --no-deps --force-recreate strfry-exporter
docker compose ps strfry-exporter
```

段階 2（relay のルール。1.1.3 への入れ替えも戻すならそれも一緒に）を戻す場合は、ラベルを戻すために relay の作り直しが要ります。段階 2 と同じ順序で行ってください。

```sh
cd /srv/compose/yabu-me
patch -p1 -R < /srv/compose/repos/strfry_exporter/deploy/compose-relay-metrics-block.diff   # relay のルールを元に戻す
docker compose config -q
docker compose stop strfry-router strfry-bot
docker compose up -d --no-deps --force-recreate strfry-relay
docker compose ps strfry-relay
docker compose up -d --no-deps --force-recreate strfry-router strfry-bot
docker compose ps strfry-router strfry-bot
```

`patch -R` が通らないとき（ほかの変更が入っているなど）は、`compose.yaml.bak-YYYYMMDD` と `prometheus.yaml.bak-YYYYMMDD` から戻し、同じ順序で作り直してください。

## kind の合計も残したい場合（任意）

既定の設定は、許可リストにない kind の系列をスクレイプの時点で捨てるので、その合計も残りません（1.1.3 には `strfry_write_events_total` が無く、差し引きでも出せない）。合計が要る場合は、**捨てる前に集約**します。

1. prometheus.yaml の job "strfry-relay" から `metric_relabel_configs` の 3 つのルールを外す（ローカルの Prometheus には全 kind を入れる）。
2. `optional/strfry-kind-rules.yaml` を Prometheus にマウントし、`rule_files:` に足す。これで `strfry:nostr_events_by_class:rate5m{class=regular|replaceable|ephemeral|addressable}` ができる。
3. `remote_write` に `write_relabel_configs` として同じ許可リストのルール（mark して drop）を足し、Mimir には許可リストの kind と集約済みの系列だけを送る。

ローカルの TSDB には kind ごとの系列（最大で 65,536 本）が入ります。メモリに余裕があるときだけ使ってください。
