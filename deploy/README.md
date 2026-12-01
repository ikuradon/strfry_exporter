# 本番（suwako /srv/compose/yabu-me）への適用案

`compose.yaml.diff` と `prometheus.yaml.diff` は、2026-12-02 時点の本番ファイルに対する差分です（`patch -p1` で当てられる形）。
設計の背景は `docs/design-v2.md` を参照してください。D7（router と bot の pidns）と D5（compact）はこの変更に含めていません。

| ファイル | 中身 |
|---|---|
| `compose.yaml.diff` | strfry-exporter を v2 に置き換える（namespace を共有しない、DB は読み取り専用、internal_network のみ）。Traefik のルールに `!Path(`/metrics`)` を足して、relay の `/metrics` が外から見えないようにする。 |
| `prometheus.yaml.diff` | job "strfry-relay" のスクレイプ先を relay 本体（`strfry-relay:7777`）に変える。`strfry_authenticated_connections_current` は drop。`nostr_events_total` は kind の許可リストだけ残す。新しく job "strfry-exporter"（`strfry-exporter:9777`）を足す。 |

## 手順

```sh
cd /srv/compose/repos/strfry_exporter
git fetch && git checkout <このブランチ、またはマージ後の main>

cd /srv/compose/yabu-me
cp compose.yaml compose.yaml.bak-$(date +%Y%m%d)
cp config/prometheus/prometheus.yaml config/prometheus/prometheus.yaml.bak-$(date +%Y%m%d)
patch -p1 --dry-run < /srv/compose/repos/strfry_exporter/deploy/compose.yaml.diff
patch -p1 --dry-run < /srv/compose/repos/strfry_exporter/deploy/prometheus.yaml.diff
#  ↑ 両方とも通ったら --dry-run を外して当てる
docker compose config -q

# 1) exporter（relay には触らない。--no-deps が要る）
docker compose build strfry-exporter
docker compose up -d --no-deps strfry-exporter
docker compose ps strfry-exporter            # healthy になること

# 2) Prometheus（設定の再読み込みのため再起動する。--web.enable-lifecycle は無効なので）
docker compose up -d --no-deps --force-recreate prometheus

# 3) Traefik のルール（ラベルが変わるので relay を作り直す ＝ relay の再起動になる）
#    → 人が少ない時間帯に。router と bot も pidns を共有しているので一緒に落ちる。
#      今の構成だと戻らないことがある（下の「注意」）。
docker compose up -d --no-deps strfry-relay
docker compose up -d --no-deps strfry-router strfry-bot   # 念のため。止まったままなら起こす
```

### 確認

```sh
# exporter（internal_network にしかいないので、Prometheus のコンテナから見る）
docker compose exec prometheus wget -qO- http://strfry-exporter:9777/metrics | grep '^strfry_'
docker compose exec prometheus wget -qO- http://strfry-relay:7777/metrics | head
# Prometheus の targets: strfry-relay と strfry-exporter の両方が up=1
docker compose exec prometheus wget -qO- 'http://localhost:9090/api/v1/query?query=up'
# /metrics が外から見えないこと（404 か njump のページになる）
curl -s -o /dev/null -w '%{http_code}\n' -H 'Accept: application/nostr+json' https://yabu.me/metrics
# NIP-11 と websocket は今までどおりのこと
curl -s -H 'Accept: application/nostr+json' https://yabu.me/ | head -c 200
```

見るべき値の例: `strfry_exporter_collect_success` が 3 つとも 1、`strfry_lmdb_readers_max` が 256、`strfry_lmdb_file_size_bytes` が `ls -l data.mdb` と一致、`rate(strfry_lmdb_write_txns_total[5m])` がおよそ 80/s。

## 注意

- **job "strfry-relay" の中身が変わります。** これまでは exporter（:8080）でしたが、今後は relay 本体になります。古い `strfry_event_total`、`strfry_dbsize_total`、`strfry_open_connections` は出なくなります。Grafana のパネルとアラートの付け替えは Mira と調整してください（対応表は `docs/design-v2.md` の §2 と §5）。
- relay の再起動を伴うのは手順 3（Traefik のラベル）だけです。exporter と Prometheus の変更は relay を止めません。
- 今の構成では、relay を再起動すると pidns を共有している router と bot が SIGKILL され、「failed to join PID namespace … is restarting」で戻らないことがあります（12/2 08:08 JST に bot が実際にこの状態になった）。手順 3 の後は必ず `docker compose ps` で確認してください。根本的な対策は D7（別の Item）で扱います。
- exporter のイメージは distroless の nonroot（uid 65532）です。`data.mdb` と `lock.mdb` は 0644、ディレクトリは 0755 なので読めます。権限が変わったら `strfry_exporter_collect_success` が 0 になります。
- lock.mdb の構造は x86_64 の liblmdb 0.9.x（format 0x10001）を前提にしています。strfry のイメージの liblmdb が変わって format が違うと、lock の collector が失敗を報告します（勝手に値を読み違えることはありません）。

## 元に戻す

```sh
cd /srv/compose/yabu-me
cp compose.yaml.bak-YYYYMMDD compose.yaml
cp config/prometheus/prometheus.yaml.bak-YYYYMMDD config/prometheus/prometheus.yaml
docker compose up -d --no-deps --force-recreate prometheus
# 古い exporter は relay の netns に入るので、relay が動いているときに:
docker compose up -d --no-deps strfry-exporter
```
