# strfry_exporter v2 設計書（叩き台）

- 対象: やぶみ（yabu.me）の strfry 用 exporter（github.com/ikuradon/strfry_exporter、現行 b101b55）
- 作成: 2026-12-02。本番（suwako）は読むだけで調べた（docker の操作・設定変更なし）。
- 状態: D1〜D10 は推奨どおりで決定（D5 の compact と D7 は別の Item）。フェーズ 1 を実装した。
- **前提の更新（レビュー 1 回目の後）:** relay は近く **strfry 1.1.3 のタグをソースから、今と同じ custom.Dockerfile（Debian bookworm、glibc、liblmdb 0.9.24 相当）でビルドしたもの**に替える見込み（公式の Alpine イメージは使わない）。LMDB の ABI は今と同じ。1.1.3 の `/metrics` は `nostr_client_messages_total`、`nostr_relay_messages_total`、`nostr_events_total` の 3 系列だけで、`nostr_events_total` は受け取った時点で数える。§2・§5.2・§6・§7 はこの前提で直した。適用の手順は `deploy/README.md` にある。
- 実装で設計から変えた点:
  - `strfry_lmdb_txn_id` は counter の命名規則に合わせて **`strfry_lmdb_write_txns_total`** にした。
  - リーダー表のメトリクスを整理した:
    - `reader_slots_used` → `reader_slots_high_water`（high-water mark であって、今の使用数ではない）
    - 今の占有数として `reader_slots_claimed`（PID が入っているスロット）を新しく足した
    - `readers_active` → `reader_slots_pinning`（スナップショットを掴んでいるスロット。死んだプロセスのスロットも LMDB が掃除するまで数える）
  - meta は 2 回続けて同じ内容が読めるまで最大 5 回読む。2 つの meta が両方とも正しくなければ失敗にする（liblmdb の `mdb_env_read_header` と同じ）。I/O エラーのときに片方の meta へ逃げることはしない。
  - txnid の逆行の扱い:
    - data.mdb の device と inode が変わった（compact した DB に入れ替えた）ときは、その値をすぐに受け入れる。
    - 同じファイルで txnid が下がった値は、3 回続けて読めるまで出さない。
    - 「まだ値がない」状態は別のフラグで持つので、txnid の 0 も正しく扱える。
  - lock.mdb について:
    - ファイル全体を読んだあとにヘッダーを読み直し、両者の関係が正しいかを確かめる（最大 5 回）。
    - glibc の mutex（`__kind`=0x90）と padding を確かめ、違うビルドなら `collect_success=0` にする。
    - スナップショットの読み取りと経過時間の追跡（read と Observe）は、スクレイプとバックグラウンドのサンプリングの間で直列に行う。
  - `strfry_lmdb_freelist_depth` を追加した。
  - `strfry_lmdb_file_size_bytes` などは collector `file`、meta ページは `meta`、リーダー表は `lock` に分けた。失敗した collector のメトリクスは出さない（古い値を出し続けない）。
  - `strfry_lmdb_oldest_reader_age_seconds` は「最新の txn より遅れていると最初に観測してからの時間」。最新の txn にいるリーダーは数えない（書き込みがないときに誤って古く見えないように）。
  - コンテナは distroless の nonroot（uid 65532）。compose で `user:` は指定しない。

---

## 0. 要約

1. 今の exporter は 30 秒ごとに `strfry scan --count` を 24 回実行し、kind インデックスを**毎回約 3,700 万件**走査している。各回の完了を待たずに次の回が始まる。`lsof` で接続数を数えるために relay と netns/pidns を共有しており、12/2 05:35 に relay が落ちたとき SIGKILL（exit 137）で巻き込まれ、再起動にも失敗したまま止まっている。
2. strfry 本体の `/metrics`（:7777）は既にトラフィック・書き込み・接続数を出している。これを **Prometheus から直接スクレイプ**し、exporter からは重複するもの（接続数）を消す。
3. v2 の exporter は **relay と namespace を一切共有しない独立コンテナ**にする。LMDB は **API で開かず**、`data.mdb` の meta ページと `lock.mdb` のリーダー表をファイルとして読むだけにする（読み取り専用マウント、リーダースロットもロックも使わない）。relay の再起動にも LMDB の肥大化にも影響しない。
4. 追加する中心は「DB の大きさ・書き込みトランザクションの速さ（router も含む全 writer）・長く居座るリーダー（DB 肥大化の原因）・exporter 自身の健全性」。router の接続状態と plugin の再起動は、既にある Alloy → Loki のログから取る。コンテナの再起動は Alloy の cAdvisor から取る。
5. ついでに見つけたこと:
   - relay の `/metrics` が **インターネットから見えている**
   - `nostr_events_total` の kind ラベルが**際限なく増える**（1.5 時間で 544 種類）
   - `strfry_authenticated_connections_current` が**負の値**（upstream のバグ）
   - router と bot も relay の pidns を共有しているので、relay が落ちると毎回巻き込まれて落ちる

---

## 1. 現状と問題点

### 1.1 今の exporter がしていること（main.go 113 行）

| メトリクス | 型 | 取り方 | 周期 |
|---|---|---|---|
| `strfry_event_total{kind}` | gauge | 固定の 24 kind それぞれについて `/app/strfry scan --count '{"kinds":[k]}'` を順に実行 | 30 秒ごと（完了を待たない） |
| `strfry_dbsize_total` | gauge | `os.Stat("/app/strfry-db/data.mdb").Size()` | 30 秒 |
| `strfry_open_connections` | gauge | `lsof -ni:7777 -sTCP:ESTABLISHED` の出力の行数 | 30 秒 |

本番での動かし方（`/srv/compose/yabu-me/compose.yaml`）:

- イメージは relay と同じ `local/strfry:custom`（node:24 ベース）。entrypoint はホストで 2023-10 にビルドしたバイナリ（`../repos/strfry_exporter/strfry_exporter`、Go 1.20、client_golang 1.15）を bind したもの。
- `pid: service:strfry-relay`、`network_mode: service:strfry-relay`。:8080 は relay のネットワーク上に出ている（スクレイプ先は `yabu-me-strfry-relay-1:8080`）。

### 1.2 問題点

| # | 問題 | 影響 |
|---|---|---|
| P1 | **relay と pidns/netns を共有している。** pidns の pid 1（relay）が死ぬと、カーネルが同じ pidns の全プロセスを SIGKILL する。その後の再起動は「cannot join network namespace … is restarting」で失敗し、Docker は再試行しない。 | 12/2 05:35 JST（20:35:58Z）に exit 137。`RestartCount=1` で **止まったまま**。restart: always でも戻らない。 |
| P2 | **`strfry scan --count` を 30 秒ごとに 24 回。** kinds だけのフィルタなのでインデックスだけの走査だが、全件をたどる。最後の値で見ると、kind 7 が 1,270 万件、1 が 745 万件、5 が 723 万件、9735 が 494 万件など、**合計で約 3,740 万件を 1 回ごとに**たどっている。件数を数えるために levId のハッシュ集合を持つので、kind 7 だけでも数百 MB のメモリを使う。 | CPU・メモリ・ページキャッシュを圧迫する（DB は 187 GiB、RAM は 125 GiB）。 |
| P3 | **完了を待たずに次の回を始める**（`go fetchEventCount()` を 30 秒ごとに起動）。1 回が 30 秒を超えると、長い読み取りトランザクションが重なっていく。 | 開いたままの読み取りトランザクションが古いスナップショットを掴み、LMDB が空きページを再利用できない → **DB ファイルの肥大化**。今の 187 GiB のうち、freelist の木が 47,850 ページある（下の 1.3）。 |
| P4 | lsof での数え方が不正確。ヘッダー行も 1 行と数える（+1）。pidns を共有するほかのプロセスの :7777 宛てソケットも数える。 | strfry 自身の `strfry_connections_current` と重複し、しかも不正確。 |
| P5 | 失敗してもログに出すだけ。gauge は**最後の値を出し続ける**。exporter が健全かを示すメトリクスがない。 | scan が失敗し続けていても、ダッシュボードは「正常」に見える。 |
| P6 | 名前の付け方。gauge に `_total` が付いている（`strfry_dbsize_total`、`strfry_event_total`）。 | Prometheus の慣習に反し、counter と誤解されやすい（rate() を掛けたくなる）。 |
| P7 | ビルドが再現できない。ホストでビルドしたバイナリを bind している。kind の一覧とパスがハードコード。`ListenAndServe` のエラーを無視している。 | 運用しづらい。 |

### 1.3 本番で測った値（2026-12-02 08:00 JST 頃）

- `data.mdb` は 200,508,964,864 B（186.7 GiB）、`lock.mdb` は 16,512 B（maxreaders 256）。ディスク `/`（md0 RAID1 NVMe 1.8T）の残りは 510G（使用率 70%）。
  - 依頼文の「125GB」は RAM（125 GiB）の値だと思われる。DB ファイルの実サイズは 187 GiB。
- meta ページ（`data.mdb` 先頭 8 KiB を読んだもの）:
  - `last_pg` は 48,952,451（つまり使用ページ数 × 4 KiB ＝ ファイルサイズ）、txnid は 761,354,088。
  - FREE_DBI（空きページの一覧を持つ木）: depth 3、branch 169、leaf 37,505、overflow 10,345 ページ、204,484 エントリ。
  - **空きページ数そのものは meta からは分からない。** ただ、この木の大きさから見ると上限で約 2,400 万ページ（約 90 GiB）。かなりの空きを内部に抱えている可能性がある（実際の数は未計測）。
- 書き込みトランザクションの速さ: `lock.mdb` の txnid が 10 秒で 801 増えた → **約 80 txn/s**。
- リーダー表: 使用スロット 20、pid 1（relay）と pid 40（router か bot）。このときの最大の遅れは 2 txn で、健全。
- relay の `/metrics`（再起動から約 1.5 時間後）:
  - `strfry_write_events_total` は 485,769（約 88 件/秒）。その**大半は ephemeral の kind 22xxx**（上位 15 kind のうち 14 個が 22xxx）。
  - `strfry_write_time_microseconds_total` は 1,643 秒 → **writer スレッドが時間の約 3 割を使っている**。
  - `nostr_events_total` の kind の種類は**すでに 544**（最小 0、最大 34235）。
  - `strfry_authenticated_connections_current` は **−21,509**（upstream のバグ。認証していない接続が切れたときにも減らしている）。
  - `strfry_connections_current` は 1,103。
- relay の再起動の記録: 20:35Z（クラッシュ。exporter は exit 137）と 21:29Z（exit 0）。router と bot も同じ時刻に巻き込まれて再起動しているが、今回はたまたま復帰している。

---

## 2. strfry の /metrics との重複と、どちらに寄せるか

| 今の exporter | strfry `/metrics` | 判断 |
|---|---|---|
| `strfry_open_connections`（lsof） | 1.1.3 には**なし**（master の `strfry_connections_current` は 1.1.3 に無い） | exporter からは削除（lsof には pidns と netns の共有が要るため）。接続数は当面取れない。代わりは Traefik のメトリクス（host の traefik-prometheus）か、1.1.3 以降の upstream。 |
| `strfry_event_total{kind}`（DB にある件数の絶対値。scan で取得） | `nostr_events_total{kind}`（relay の再起動以降に**relay が受け取った**件数の counter。1.1.3 は受け取った時点で数える） | 意味が違うので重複ではない。受け取りの速さは strfry の counter で見る。kind 別の**絶対件数はやめる**（重いので。§8 の D4）。 |
| `strfry_dbsize_total` | なし | exporter に残し、`strfry_lmdb_file_size_bytes` に改名する。 |
| — | `nostr_client_messages_total{verb}` / `nostr_relay_messages_total{verb}` | strfry から直接取る（exporter は同じものを作らない）。 |
| — | master にだけある `strfry_write_*`、`strfry_slow_client_terminations_total`、`strfry_auth_*` | **1.1.3 には無い。** writer の稼働率、reject の率、接続数は 1.1.3 では取れない。書き込みの有無は exporter の `strfry_lmdb_write_txns_total` で見る。 |

strfry の `/metrics` を使うときの注意:

- **relay のプロセスの中だけの値。** router（`strfry router`、別プロセス）が受け取った分（上流・mirror・zap からの取り込み）は `nostr_events_total` に**入らない**。全 writer（relay・router・cron）をまとめた書き込みの速さは、v2 の `strfry_lmdb_write_txns_total`（後述）で見る。
- relay が再起動すると counter は 0 に戻る（Prometheus の rate/increase は扱えるので問題ない）。
- `nostr_events_total{kind}` は kind が何でも 1 つの系列になる（クライアント次第で 0〜65535）。**メトリクスの relabel で許可リストに絞る**（§6.2）。捨てた kind の合計は残らない。要るなら、捨てる前にローカルの recording rule で class ごとに集約する（`deploy/README.md` の任意手順）。
- master ビルドの `strfry_authenticated_connections_current` はバグで負の値になる（1.1.3 には無いので、drop の設定は入れていない）。

---

## 3. 新しい構成

```
                       internal_network（internal: true）
 ┌──────────────────────────────────────────────────────────────────────┐
 │                                                                      │
 │  [strfry-relay] :7777 ──/metrics────────────┐                         │
 │       │ (pid 1)                             │ 30s                     │
 │       │ LMDB rw                             ▼                         │
 │  [strfry-router] [strfry-bot]          [prometheus] ──remote_write──▶ Mimir
 │       │ （pidns 共有は今のまま。§8 の D7）   ▲                         │
 │       ▼                                     │ 30s                     │
 │  ./data/strfry/database/{data,lock}.mdb     │                         │
 │       │ （bind、:ro）                       │                         │
 │       ▼                                     │                         │
 │  [strfry-exporter v2] :9777 ──/metrics──────┘                         │
 │     ・pid/net とも共有しない。depends_on なし。                        │
 │     ・LMDB を API で開かない（ファイルを pread するだけ）                │
 └──────────────────────────────────────────────────────────────────────┘

 ホストの Alloy（/srv/monitoring、既存）
   ├ cAdvisor → Mimir   : container_start_time_seconds など（再起動・稼働時間）
   ├ docker logs → Loki : router の接続/切断、write policy plugin のエラーと再起動
   └ node（unix）→ Mimir : / の空き容量
```

ポイント:

- **relay が再起動しても exporter は無関係に動き続ける。** その間 relay の `/metrics` は取れない（`up{job="strfry-relay"}=0`）が、exporter は DB の状態とリーダー表（relay が消えたこと）を出し続ける。
- **exporter は LMDB の API を使わない**。理由（§4.1）は、pidns が違うプロセスが LMDB を普通に開くと、リーダー登録の fcntl ロックが pid 番号でぶつかるから。だから router と bot は pidns を共有しているのだと思われる。v2 では読み取り専用でファイルを読むだけにして、この制約から外れる。
- 余計な権限は持たない（docker.sock なし、/proc なし、strfry.conf も不要）。

---

## 4. LMDB を別プロセスから読むときの注意と、v2 の読み方

### 4.1 なぜ API で開かないか

| 注意点 | 内容 |
|---|---|
| リーダーロックと pidns | LMDB は読み取りトランザクションを始めるとき、`lock.mdb` の「自分の pid と同じ番号のバイト」に fcntl のロックを取る（生きているリーダーの判定に使う）。pidns が違うと、relay（pid 1）と exporter（自分の ns では pid 1）がぶつかり、`EAGAIN` で失敗するか、生死の判定が狂う。**今は pidns を共有してこれを避けている。それが relay に巻き込まれて止まる原因（P1）でもある。** |
| 長い読み取りトランザクション | リーダーが掴んでいるスナップショットより新しい txn で解放されたページは再利用できない。今の `scan` のように数十秒〜数分のトランザクションを重ねると、その間（約 80 txn/s）に解放されたページが全部「使えない空き」になり、ファイルが伸びる。**LMDB のファイルは縮まない**（縮めるには compact が要る）。 |
| リーダースロットの枯渇 | maxreaders は 256。異常終了したリーダーのスロットは、同じ pidns の生存確認で掃除される。pidns が違うと誤って掃除される／掃除されないことがある。 |
| ページキャッシュ | DB 187 GiB に対して RAM 125 GiB。インデックスを大きく走査すると、relay の熱いページがキャッシュから追い出される。 |

### 4.2 v2 の読み方（フェーズ分け）

**フェーズ 1（推奨。最初にこれだけ作る）: 純粋な Go、cgo なし、ファイルを pread するだけ**

- `data.mdb` の先頭 2 ページ（meta 0/1）を pread する。magic（0xBEEFC0DE）と version を確かめ、txnid が大きい方を採用する。
  - 1 回あたり 8 KiB を読むだけ。meta はページ単位で更新され、壊れた読み取りは magic と txnid の検査で弾ける。
- `lock.mdb` を pread する（16 KiB）。ヘッダーの `mti_magic` と `mti_format` を確かめ（本番は 0x10001）、`mti_txnid`、`mti_numreaders`、各スロットの `{txnid, pid, tid}` を読む。
  - 構造体のオフセットは Debian bookworm の liblmdb0（0.9.24、x86_64、robust pthread mutex）向け。**format の値が違ったら読むのをやめて、エラーのメトリクスを出す。**
  - ※ 本番のファイルで、このレイアウトで正しく読めることは確認済み（§1.3 の値）。
- **リーダースロットを取らず、ロックもしない** → relay に何の影響もない。マウントは `:ro` でよい。

**フェーズ 2（任意。§8 の D3）: cgo の lmdb-go で `MDB_RDONLY|MDB_NOLOCK|MDB_NORDAHEAD` で開く**

- 取れるもの: 名前付き DB（Event、EventPayload、Event__kind、Event__created_at …の 16 個）ごとの `mdb_stat`（件数・ページ数）。これは各 DB のレコードを読むだけなので O(1)。それと、`Event__created_at` の最初と最後のキー（カーソルの first/last で数ページ）。
- NOLOCK なのでリーダー登録はしない。代わりに「開始時の txnid T、終了時の txnid が T+1 以下なら正しく読めた。そうでなければ最大 5 回までやり直し、だめなら失敗として記録」という検査をする。
  - 根拠: 書き手は、T のスナップショットから辿れるページを T+1 で解放しても、それを再利用できるのは T+2 以降。
  - 約 80 txn/s なので 1 txn は平均 12 ms。数ページを読む操作なら間に合う。
- 危険: 再利用されたページのゴミを辿ると、ファイル末尾より先を指して SIGBUS で落ちることがありうる（まれ）。落ちても restart で戻るし、relay には影響しない。

**やらないこと**

- kind 別の絶対件数、正確な空きページ数（freelist を全部歩く必要があり、47,850 ページ ≈ 196 MB を読む。登録なしの読み方では、読んでいる途中でスナップショットが壊れる）。§8 の D4 と D5 を参照。

### 4.3 収集のしかた

- フェーズ 1 は 1 回数 µs なので、**スクレイプのたびにその場で読む**（Collector の実装。古い値を出し続けない）。
- リーダーの「経過秒数」は 1 回のスナップショットでは分からない。**バックグラウンドで 5 秒ごとにリーダー表を読み**、`(slot, pid, tid, txnid)` が最初に見えた時刻を覚えて経過時間を出す。
- フェーズ 2 は 60 秒ごとにバックグラウンドで読んでキャッシュし、各読み取りに 2 秒のタイムアウトを付ける。
- どの collector も `strfry_exporter_collect_success` / `_last_success_timestamp_seconds` / `_duration_seconds` を出す（P5 の対策）。

---

## 5. メトリクス一覧

### 5.1 exporter v2 が出すもの

| 名前 | 型 | ラベル | 取り方 | 頻度 | コスト |
|---|---|---|---|---|---|
| `strfry_lmdb_file_size_bytes` | gauge | — | `stat(data.mdb).st_size` | スクレイプごと | ≈0 |
| `strfry_lmdb_file_allocated_bytes` | gauge | — | `st_blocks*512`（sparse 部分を除いた実使用量） | 同上 | ≈0 |
| `strfry_lmdb_map_size_bytes` | gauge | — | meta の `mm_mapsize` | 同上 | 8 KiB の pread |
| `strfry_lmdb_page_size_bytes` | gauge | — | meta の FREE_DBI `md_pad` | 同上 | 同上 |
| `strfry_lmdb_used_bytes` | gauge | — | `(mm_last_pg+1)*psize` | 同上 | 同上 |
| `strfry_lmdb_write_txns_total` | counter | — | meta の `mm_txnid`（単調増加。compact で戻る。data.mdb が入れ替わった（device と inode が変わった）ときはすぐに受け入れ、同じファイルで下がった値は 3 回続けて読めるまで出さない）。`rate()` で**全 writer（relay・router・cron）合計の書き込み txn/s** になる | 同上 | 同上 |
| `strfry_lmdb_freelist_depth` | gauge | — | FREE_DBI の `md_depth` | 同上 | 同上 |
| `strfry_lmdb_freelist_entries` | gauge | — | FREE_DBI の `md_entries` | 同上 | 同上 |
| `strfry_lmdb_freelist_pages` | gauge | `type`=branch\|leaf\|overflow | **freelist の木そのもの**のページ数。空きページ数ではなく、空きバイト数にも換算できない。増え方の傾向を見るだけ | 同上 | 同上 |
| `strfry_lmdb_readers_max` | gauge | — | `(size(lock.mdb)-128)/64` | 同上 | 16 KiB の pread |
| `strfry_lmdb_reader_slots_high_water` | gauge | — | `mti_numreaders`（これまでに使われたスロット数の最大。今の使用数ではない） | 同上 | 同上 |
| `strfry_lmdb_reader_slots_claimed` | gauge | — | PID が入っているスロットの数。**今の占有数**はこれ（÷ readers_max） | 同上 | 同上 |
| `strfry_lmdb_reader_slots_pinning` | gauge | — | PID と txnid が入っているスロット ＝ テーブル上で再利用を妨げる候補。プロセスが生きているかは確かめない（別の pidns なので）。死んだプロセスのスロットも、LMDB が掃除するまで数える | 同上 | 同上 |
| `strfry_lmdb_oldest_reader_txn_lag` | gauge | — | 最後の txnid（ヘッダーを読み直した値）− pin されている最小の txnid | 同上 | 同上 |
| `strfry_lmdb_oldest_reader_age_seconds` | gauge | — | 同じスナップショットが最新より遅れていると観測し続けた時間の最大値（最初に遅れを見たサンプルから数える。5 秒単位） | 5 秒ごと | ≈0 |
| `strfry_lmdb_db_entries` | gauge | `db`（16 種、固定） | フェーズ 2: `mdb_stat`。`db="Event"` が**保存されている総件数** | 60 秒 | 数ページ |
| `strfry_lmdb_db_pages` | gauge | `db`, `type` | フェーズ 2: どのインデックスが太っているか | 60 秒 | 同上 |
| `strfry_events_oldest_created_at_seconds` / `strfry_events_newest_created_at_seconds` | gauge | — | フェーズ 2: `Event__created_at` の first/last | 60 秒 | 数ページ |
| `strfry_exporter_collect_success` | gauge | `collector`（file, meta, lock。フェーズ 2 で dbstat） | 最後の収集が成功したか（1/0）。失敗した collector の値は出さない。**欠測はこれで監視する** | 各回 | — |
| `strfry_exporter_last_success_timestamp_seconds` | gauge | `collector` | — | 各回 | — |
| `strfry_exporter_collect_duration_seconds` | gauge | `collector` | — | 各回 | — |
| `strfry_exporter_build_info` | gauge | `version`, `revision`, `goversion` | — | — | — |
| `go_*` / `process_*` | 標準 | — | client_golang の標準 collector | — | — |

廃止するもの: `strfry_event_total`、`strfry_dbsize_total`、`strfry_open_connections`（§2）。

### 5.2 strfry の /metrics から直接取るもの（新しい job "strfry-relay"）

strfry 1.1.3 では `nostr_client_messages_total{verb}`、`nostr_relay_messages_total{verb}`、`nostr_events_total{kind}`（受け取った時点で数える。許可リストに絞る）の 3 系列だけ。今の master ビルドにある `strfry_write_*`、`strfry_connections_current`、`strfry_auth_*` などは 1.1.3 では取れない。

`up{job="strfry-relay"}` がそのまま relay が生きているかの指標になる。

### 5.3 既にある Alloy（cAdvisor / Loki / node）から取るもの（コードは不要）

| 知りたいこと | 元のデータ | 例 |
|---|---|---|
| relay・router・bot・exporter の再起動回数と稼働時間 | cAdvisor の `container_start_time_seconds`（compose のサービス名ラベルは許可済み） | `changes(container_start_time_seconds{container_label_com_docker_compose_service="strfry-relay"}[1h])`、`time() - container_start_time_seconds{…}` |
| コンテナが止まったまま | cAdvisor は動いているコンテナしか出さない | `absent(container_start_time_seconds{container_label_com_docker_compose_service="strfry-router"})` ※ ラベル名は Mira の環境で確認 |
| router の上流・下流ごとの接続状態 | Loki `{container="yabu-me-strfry-router-1"}` の `<group>: Connected to <url>` / `Disconnected from` / `Error connecting to` | `sum by (url) (count_over_time({container="yabu-me-strfry-router-1"} \|~ "Disconnected from\|Error connecting to" \| regexp "(?P<group>\\S+): (?:Disconnected from\|Error connecting to) (?P<url>wss?://\\S+)" [15m]))` |
| write policy plugin の異常と再起動 | Loki の relay と router: `Plugin error:`（エラーになると plugin を作り直す）と `Setting up write policy plugin`（起動時に 1 回 + 作り直すたび） | `count_over_time({container=~"yabu-me-strfry-(relay\|router)-1"} \|= "Plugin error:" [10m])` |
| DB の書き込みエラー | Loki relay の `Error writing` | 同上 |
| ディスクの空き | node の `node_filesystem_avail_bytes{mountpoint="/"}`（DB は / の md0 上） | `predict_linear(...[6h], 7*86400)` |

router を Prometheus のメトリクスにしたい場合は、Loki のルーラーの recording rule にするか、strfry の router に /metrics を足すパッチ（upstream）を書くか（§8 の D8）。

---

## 6. compose と Prometheus の変更案

### 6.1 compose.yaml（strfry-exporter を置き換え）

```yaml
  strfry-exporter:
    image: local/strfry-exporter:v2
    build:
      context: ../repos/strfry_exporter      # リポジトリに Dockerfile（multi-stage、フェーズ 1 は distroless/static）を置く
    restart: always
    command:
      - --db-dir=/strfry-db
      - --listen=:9777
      # - --enable-dbstat        # フェーズ 2（cgo 版のイメージのとき）
    user: "65534:65534"           # DB ファイルは 0644、ディレクトリは 0755 なので読める
    read_only: true
    volumes:
      - type: bind
        source: ./data/strfry/database/
        target: /strfry-db/
        read_only: true
    networks:
      - internal_network
    mem_limit: 128m
    cpus: 0.25
    # pid: / network_mode: / depends_on: は書かない（relay の再起動から切り離す）
```

今の定義から消すもの: `pid: service:strfry-relay`、`network_mode: service:strfry-relay`、`depends_on`、strfry.conf の bind、`local/strfry:custom` イメージの使用、ulimits。

### 6.2 prometheus.yaml

実際の差分は `deploy/prometheus.yaml.diff`。

- job "strfry-relay" のスクレイプ先は `strfry-relay:7777`（relay 本体）。`nostr_events_total` は kind の許可リスト（0, 1, 3–8, 16, 40–42, 1059, 1111, 1984, 9734, 9735, 10000, 10002, 30023）だけを、mark してから drop する 2 段階で残す（RE2 には否定先読みがないので）。
- job "strfry-exporter" のスクレイプ先は `strfry-exporter:9777`。
- 今ある job "strfry-relay"（`yabu-me-strfry-relay-1:8080` = 今の exporter）の中身が変わる。Grafana のダッシュボードで `strfry_event_total` / `strfry_dbsize_total` / `strfry_open_connections` を使っているパネルの修正が要る（Mira と相談）。
- 許可しなかった kind の合計は、スクレイプの時点で捨てるので残らない（1.1.3 には `strfry_write_events_total` が無く、差し引きでも出せない）。要るなら捨てる前に集約する。ローカルの Prometheus には全 kind を入れ、recording rule `strfry:nostr_events_by_class:rate5m{class}`（`deploy/optional/strfry-kind-rules.yaml`）で集約し、remote_write の `write_relabel_configs` で生の kind を許可リストに絞る（`deploy/README.md`）。

### 6.3 Traefik（/metrics が外から見えている問題）

relay のルーター条件 `Host(yabu.me) && PathPrefix(/) && (Header(Upgrade, websocket) || Header(accept, application/nostr+json))` は、`Accept: application/nostr+json` を付けた `GET /metrics` を通してしまう。strfry は URL を Accept より先に見るので、**`curl -H 'Accept: application/nostr+json' https://yabu.me/metrics` で中身が返る**（実際に確認した）。

対策（`deploy/compose-relay-metrics-block.diff`）: relay のルーターのルールに `!Path(`/metrics`)` を足す（外れたリクエストは njump に落ちて 404）。ラベルの変更なので relay の作り直しが要る。そのため、strfry 1.1.3 への入れ替えで relay を作り直すときに一緒に当てる（router・bot を止める → relay を作り直す → router・bot を作り直す。`deploy/README.md` の段階 2）。別のコンテナ（nip05 など）に遮断用のルーターを置く案は採らない。そのコンテナが止まったり作り直されたりすると遮断が外れ、relay のルーターが `/metrics` を受けてしまうため。

---

## 7. アラート案（Mira と相談するための叩き台）

| 名前 | 式（PromQL / LogQL） | for | 重大度 | 意図 |
|---|---|---|---|---|
| StrfryRelayDown | `up{job="strfry-relay"} == 0` | 2m | critical | relay が落ちている、または応答しない |
| StrfryExporterDown | `up{job="strfry-exporter"} == 0 or absent(up{job="strfry-exporter"})` | 5m | warning | 今回のように止まったまま、を拾う |
| StrfryContainerMissing | `absent(container_start_time_seconds{container_label_com_docker_compose_service=~"strfry-router"})`（router・bot・exporter それぞれ） | 5m | critical（router）/ warning | 「止まったまま」を cAdvisor 側でも拾う |
| StrfryRestarted | `changes(container_start_time_seconds{container_label_com_docker_compose_service=~"strfry-(relay\|router)"}[15m]) > 0` | 0m | warning（通知のみ） | クラッシュしたことを知る |
| StrfryNoWrites | `rate(strfry_lmdb_write_txns_total[10m]) == 0 and on() strfry_exporter_collect_success{collector="meta"} == 1` | 10m | critical | どの writer も書いていない（普段は約 80 txn/s）。exporter の欠測は下の CollectFailing で拾う |
| StrfryNoIngest | `sum(rate(nostr_client_messages_total{verb="EVENT"}[10m])) == 0` | 15m | warning | relay がクライアントから EVENT を受け取っていない（1.1.3 で取れる 3 系列から） |
| StrfryLongReader | `strfry_lmdb_oldest_reader_age_seconds > 600` | 5m | warning（3600 以上は critical） | 長い読み取りトランザクション → DB の肥大化 |
| StrfryReaderSlotsHigh | `strfry_lmdb_reader_slots_claimed / strfry_lmdb_readers_max > 0.8` | 10m | warning | スロット枯渇の前兆（high-water mark ではなく、今の占有数で見る） |
| StrfryDbGrowthFast | `deriv(strfry_lmdb_file_size_bytes[1d]) * 86400 > 5e9` | 1h | warning | 1 日 5 GB を超える成長（しきい値は実測してから決める） |
| StrfryDiskFillPredicted | `predict_linear(node_filesystem_avail_bytes{mountpoint="/"}[6h], 7*86400) < 0` | 1h | critical | 7 日以内に / が埋まる |
| StrfryExporterCollectFailing | `strfry_exporter_collect_success == 0 or absent(strfry_exporter_collect_success{collector="lock"})` | 10m | warning | **欠測の監視。** collector が失敗するとその値は出ないので、値のアラートは発火しない。レイアウトや ABI の変化（`collector="lock"`）、DB が読めない、など |
| StrfryRouterUpstreamDown（Loki） | url ごとに、15 分で `Disconnected from\|Error connecting to` が 3 回を超え、`Connected to` が 0 回 | — | warning | 上流・下流が切れたまま |
| （1.1.3 では作れないもの） | writer の稼働率（`strfry_write_time_microseconds_total`）、reject の率（`strfry_write_rejected_total`）、接続数の急減（`strfry_connections_current`） | — | — | 1.1.3 には無い系列。接続数は Traefik のメトリクスで代わりにできるか Mira と相談 |
| StrfryPluginErrors（Loki） | `sum(count_over_time({container=~"yabu-me-strfry-(relay\|router)-1"} \|= "Plugin error:" [10m])) > 0` | — | warning | write policy plugin の異常と再起動 |

---

## 8. オーナーに決めてほしい点（選択肢と推奨）

| # | 論点 | 選択肢 | 推奨 |
|---|---|---|---|
| D1 | strfry の /metrics の扱い | (a) Prometheus から直接スクレイプ / (b) exporter が読んで出し直す | **(a)**。部品が少なく、`up` がそのまま relay の生死になる。 |
| D2 | `nostr_events_total` の kind が際限なく増える | (a) 許可リストだけ残す / (b) exporter で `class`（regular/replaceable/ephemeral/addressable）にまとめて出し直す / (c) 全部取る | **(a)**。(c) は数千系列になりうる（1.5 時間で 544）。ephemeral の内訳まで要るなら (b)。 |
| D3 | LMDB の読み方 | (a) フェーズ 1 だけ（純粋な Go でファイルを読む）/ (b) (a) に加えてフェーズ 2（cgo、NOLOCK で総件数・インデックスごとのサイズ・最古/最新の時刻）/ (c) 普通に LMDB を開き、pidns を共有 | **まず (a)、落ち着いたら (b)**。(c) は今回の障害の原因そのものなので採らない。 |
| D4 | kind 別の絶対件数（今の `strfry_event_total`） | (a) やめる / (b) 1 日 1 回、メンテナンスとして relay のコンテナ内で `strfry scan --count` を順番に実行して記録（exporter の外） | **(a)**。増え方は counter で見られ、総件数はフェーズ 2 で取れる。 |
| D5 | 正確な空きページ数 | (a) freelist の木の大きさを代わりの指標にする / (b) メンテナンス時に手で測る | **(a)**。ただ、上限で約 90 GiB の空きがありうるので、**一度実測して `strfry compact` を検討する価値は高い**（別タスク）。 |
| D6 | `/metrics` が外から見えている | (a) Traefik のルールで外す / (b) このまま | **(a)**。出ているのは件数だけだが、出す必要もない。 |
| D7 | router と bot も relay の pidns を共有していて、relay が落ちると一緒に死ぬ | (a) このまま / (b) 再起動しない小さな「pidns の持ち主」コンテナ（tini と sleep だけ）を置き、relay・router・bot はそこに参加させる（k8s の pause コンテナと同じ考え方） / (c) 復帰しないときにアラートだけ出す | **(b) と (c)**（exporter とは別タスク）。(b) なら LMDB のリーダーの生存確認も今までどおり働く。 |
| D8 | router の状態をメトリクスにする方法 | (a) Loki の LogQL でアラート（すぐできる）/ (b) strfry の router に /metrics を足す（upstream に PR） | **まず (a)**。 |
| D9 | 名前が変わるので、今のダッシュボードの扱い | (a) きれいに切り替えてダッシュボードを直す / (b) 古い名前の別名を 1 か月出す | **(a)**（Mira と調整）。 |
| D10 | ビルドと配布 | (a) リポジトリに Dockerfile を置いて compose でビルド / (b) 今のようにホストでビルドしたバイナリを bind | **(a)**。ついでに Go と client_golang も最新にする。 |

---

## 9. 実装の段取り（決まってから）

1. 新しい main を作る。collector を meta / lock / dbstat に分け、フラグと Dockerfile を足す。テストは、strfry で小さな DB を作って `mdb_stat` の結果と突き合わせる。
2. ステージングで（なければ本番のファイルを `:ro` で読む別のコンテナで）値を確かめる。
3. compose・prometheus・traefik の変更（オーナーの手で適用）→ ダッシュボードとアラート（Mira）。

## 10. 調査中に気づいた、範囲外のこと

- relay が書き込んでいるものの大半（約 88 件/秒）は、ランダムな ephemeral kind（22xxx）。1 件ずつ書き込みトランザクションを作り、cron が 300 秒後に消している。writer の時間の約 3 割はこれに使われている。write policy で弾く余地がある。
- `/srv/compose/yabu-me/config/prometheus/prometheus.yaml` に meilisearch の Bearer トークンが平文で書かれている（値はここには写していない）。
- exporter の bind 元は `../repos/strfry_exporter`、ほかは `./repos/...` で、場所の決まりが揃っていない。
