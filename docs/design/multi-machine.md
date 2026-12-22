# 複数マシンでの同時稼働 (設計案)

## 目的

同じ ledger を2台以上の PC で同時に動かせるようにする。どの PC からでも起票、回答、一覧ができ、ある仕事が2台で重複して走ることはない。

## 今の作りと前提

- ledger は各 PC ローカルの bare repo で、唯一の状態でもある。サーバは ledger から全部を組み立て直せる。
- mirror (GitHub) へは `main` だけを force なしで push している (`internal/ledger/mirror.go`)。mirror から fetch する処理はない。
- 排他はローカルの ref の CAS で取っている。
  - `Ledger.Commit` は `update-ref` の期待値つき更新で、負けたら fn を再実行する。
  - claim (`refs/norman/claims/subjects/...` と `refs/norman/claims/worktrees/...`) は「ref がまだ無いときだけ作れる」で取る。
- 動いている job の状態は `refs/heads/jobs/<id>` にあり、終わると `MergeJob` で `main` に merge される。動いている間、その issue ファイルを `main` 側で変える push は pre-receive が拒否する。
- job はマシンに縛られている。Herdr の pane、worktree のパス、Claude のセッション、scratch ディレクトリは、どれもその PC にしかない。

最後の点から、**job は1台が持ち主として最後まで動かす** という形を基本にする。ledger の複製は全員で持つが、job ブランチに書くのは持ち主だけにする。

## 全体像

```mermaid
flowchart LR
  subgraph A[PC A]
    LA[("ledger A")]
    SA[server A]
  end
  subgraph B[PC B]
    LB[("ledger B")]
    SB[server B]
  end
  M[("mirror (GitHub)<br/>main / jobs / claims / nodes / requests")]
  SA <-- "fetch + merge + push" --> M
  SB <-- "fetch + merge + push" --> M
  SA --- LA
  SB --- LB
```

mirror を共有ストアとして使う。git の push は ref ごとに「期待した値なら更新」ができるので (`--force-with-lease`、作成のみなら期待値を空にする)、これを mirror 上の CAS として使う。複数 ref をまとめて取るときは `git push --atomic` を使う。

## 用語

| 用語 | 意味 |
| --- | --- |
| node | norman を動かす1台。config の `node.name` で名前をつける (既定は hostname) |
| 持ち主 (owner) | その job を動かしている node。job claim に記録する |
| mirror | 共有ストアになる git remote。今の mirror をそのまま使う |

## mirror 上の ref の配置

| mirror の ref | 書く人 | ローカルでの姿 | 中身 |
| --- | --- | --- | --- |
| `refs/heads/main` | 全 node | `refs/heads/main` | 今と同じ。merge で合わせる |
| `refs/norman/jobs/<id>` | 持ち主だけ | 持ち主は `refs/heads/jobs/<id>`、それ以外は `refs/norman/remote/jobs/<id>` | 動いている job の履歴 |
| `refs/norman/claims/jobs/<id>` | 取った node | `refs/norman/claims/jobs/<id>` | どの node が job を持つか (新設) |
| `refs/norman/claims/subjects/...` | 取った node | 同名 | 今の subject claim を全体で効かせる |
| `refs/norman/claims/worktrees/...` | 取った node | 同名 | 今の worktree claim を全体で効かせる |
| `refs/norman/nodes/<node>` | その node | 同名 | heartbeat (後述) |
| `refs/norman/requests/<node>/<uuid>` | 誰でも | 同名 | 持ち主に頼む操作 (後述) |

job ブランチを `refs/heads/` ではなく `refs/norman/jobs/` に置くのは、GitHub のブランチ一覧を汚さないためと、他の node の job を自分の `jobs/*` と取り違えないためである。

claim の commit メッセージには今の `job: <id>` に加えて `node: <name>` を入れる。

## 各部の設計

### 1. node の識別と heartbeat

- `~/.config/norman/config.yaml` に `node.name` を足す。複数 node モードは「mirror があり、かつ `node.name` が設定されている」ときだけ有効にする。どちらかが欠けていれば今とまったく同じ動きにする。
- サーバは1分ごとに `refs/norman/nodes/<node>` を force push する。中身は時刻とバージョンだけの root commit。
- heartbeat は表示と判断材料に使う (「B は 3 時間前から応答なし」)。これを見て自動で何かを奪うことはしない (後述の adopt を参照)。

### 2. main の同期

`main` は全 node が書く。書くのは issue の作成、承認、取り消し、retry、開始前の失敗、終わった job の merge、ユーザの workflow の push である。

同期ループ (今の `syncMirror` を置き換える)

1. `git fetch mirror +refs/heads/*:refs/norman/mirror/heads/* +refs/norman/claims/*:refs/norman/mirror/claims/*` (mirror 側の claim の写しも一緒に取る。ローカルの `refs/norman/claims/*` は自分の claim だけを置く場所のままにする)
2. ローカルの `main` と比べる
   - 同じなら何もしない
   - ローカルが祖先なら、ローカルの `main` を fast-forward する (期待値つき `update-ref`)
   - mirror が祖先なら push する
   - 分岐していれば `MergeJob` と同じく `merge-tree` で merge commit を作り、ローカルに書いてから push する
3. push が non-fast-forward で弾かれたら 1 に戻る

衝突をできるだけ起こさないために、次の2点を入れる。

- `main` に書く CLI とサーバの処理は、書く直前に 1 と 2 の fast-forward だけを先にやる。競合する窓が「fetch から push まで」に縮む。
- issue ファイルは id ごとに別ファイルで、動いている間は job ブランチ側にしかない。`main` で同じファイルを2台が同時に変えるのは、開始前の issue に対する操作 (片方で approve、もう片方で cancel など) と、workflow を両方の手元で直したときだけである。

それでも `merge-tree` が衝突したら、その node は push を止めて通知し、人が作業用の clone で merge して `git push origin` するまで待つ。衝突したまま自動で片方を選ぶことはしない。

ユーザの workflow の push は、今どおり手元の ledger の pre-receive で検査する。受け入れた後の mirror への中継は上の同期ループが担うので、mirror が他の node の issue で先に進んでいても、自動で merge されて届く。

### 3. job の開始と claim

今の `startJob` は「subject claim を取る → `jobs/<id>` を作る」である。複数 node モードではここを次のように変える。

1. queued の issue のうち、自分が動かしてよいものを選ぶ (次節の affinity)
2. mirror に対して、次の ref を `git push --atomic` で「まだ無いときだけ作る」
   - `refs/norman/claims/jobs/<id>` (node 名入り)
   - subject がある job なら、その subject claim
3. 成功したら、ローカルにも同じ claim ref を書き、今と同じ手順で `jobs/<id>` を作って `issue.started` を記録する。`issue.started` の data に `node` を足す
4. 失敗したら fetch して claim の持ち主を見る。自分でなければその issue は飛ばす

worktree claim (`stepWorktree`) も同じく mirror への作成のみの push で取る。worktree のパスは node ごとに違うが、同じリポジトリの同じブランチを2台で触るのは防ぎたいので、全体で効かせる。

claim の解放は「中身が自分の claim commit のときだけ消す」(`--force-with-lease=<ref>:<sha>` での削除) にする。今の `ReleaseOwned` を mirror に広げた形になる。

起動時の `recover` が孤立した claim を消す処理は、`node:` が自分のものだけを対象にする。他の node の claim は、その node の job ブランチがローカルに見えていなくても消さない。

mirror に届かないときは、新しい job を始めない。動いている job はそのまま進め、push は後で追いつかせる。

### 4. どの node が動かすか (affinity)

issue の frontmatter に `node` を足す。

| 値 | 意味 |
| --- | --- |
| `norman new` で省略 | 起票した node の名前が入る |
| 空 | どの node でも動かす。共有前に起票された issue がこれにあたる |
| `<name>` | その node だけが動かす |
| `any` | 空きのある node ならどこでも動かす |
| `!<name>` | その node 以外の、空きのある node が動かす |

既定を「起票した node」にしたのは、pane が今座っている PC に出るのが自然だからである。

否定の形は「自分以外に任せる」ためにある。手元の PC を重い作業で埋めたくないときや、手元を閉じる前に投げておきたいときに使う。`norman new` では `--node '!'` を `!<自分の名前>` の省略形として受け付ける。`!<name>` の名前は起票したときに確定させ、後で node 名が変わっても読み替えない。

動かせる node が1台も無いとき (相手の heartbeat が止まっている、自分しかいない) は queued のまま待つ。`norman list` と `norman wait` に「動かせる node がいない」と理由を出すのは段階3以降に回す。

複数の node を並べる形 (`a,b` や `!a,!b`) は入れない。node が3台以上になるまで要らないと見ている。workflow ごとの既定値 (例 `adhoc` は自分、PR レビューは `any`) は config で決められるようにする。

`limits.concurrency` は node ごとの上限のままにする。`runningAgents` は自分の `jobs/*` だけを数える。

### 5. job ブランチの複製

- 持ち主は `jobs/<id>` が動くたびに `refs/norman/jobs/<id>` へ push する。ここは持ち主しか書かないので、常に fast-forward になる。step ごとに push すると遅いので、まとめて非同期に送る (今の `syncMirror` と同じく、最後に送った sha を覚えておいて差分があれば送る)。
- 他の node は `refs/norman/jobs/*` を `refs/norman/remote/jobs/*` に fetch する。
- `ListIssues`、`EventsSince`、`JobEvents` などの読み取りは、`jobs/*` に加えて `refs/norman/remote/jobs/*` も見るようにする。これで `norman list` と `norman wait` は全 node の job を扱える。
- job が終わったら、持ち主が `MergeJob` で `main` に merge し、`main` を同期してから mirror の `refs/norman/jobs/<id>` を消す。他の node は fetch の `--prune` でローカルの写しを消す。

### 6. 他の node の job への操作 (requests)

`norman answer`、`tell`、`stop`、`retry` は job ブランチに書く操作である。持ち主以外が job ブランチに直接書くと、持ち主の書き込みと毎回競合する。そこで依頼を ref として置き、持ち主に実行させる。

1. B で `norman answer <id> ...` を実行する。job の持ち主が A なら、依頼内容 (操作の種類、引数、依頼元の node、時刻) を commit にして `refs/norman/requests/A/<uuid>` に push する
2. A のサーバは fetch で依頼を見つけ、今の `ops.Answer` などをローカルで実行する。検証 (その質問がまだ開いているか) も A が行う
3. A は結果を event として job ブランチに残し、依頼の ref を消す
4. B の CLI は「A に依頼した」と表示して戻る。結果は job ブランチの複製に現れるので、`norman wait` や `norman show` で確認できる

依頼は冪等にする。同じ uuid の依頼を2回処理しないよう、処理済みの uuid を event に記録する。

### 7. 持ち主の node が止まったとき (adopt)

pane、worktree、Claude のセッションは移せないので、自動の引き継ぎはしない。代わりに手動の `norman adopt <id>` を用意する。

- heartbeat が一定時間以上止まっている node の job だけを対象にする (`--force` で外せる)
- job claim を自分に付け替え (lease つきの上書き)、`refs/norman/jobs/<id>` を自分の `jobs/<id>` として取り込む
- 途中だった step は、今の retry と同じく新しい attempt としてやり直す。workflow は記録した step を再生できるので、終わった step はやり直さない
- worktree が要る step は、自分の手元で作り直す

止まった node が後で戻ってきたら、job claim が自分のものでない job は動かさず、ローカルの `jobs/<id>` を捨てる。

## 段階的な進め方

| 段階 | 入れるもの | これで解決すること |
| --- | --- | --- |
| 1 | node 名、heartbeat、`main` の双方向同期 | mirror への中継が詰まらない。issue と workflow が全 node に届く |
| 2 | job claim と subject / worktree claim の mirror 化、affinity | 同じ仕事が2台で走らない |
| 3 | job ブランチの複製と読み取り側の対応 | どの PC からでも全 job を `list` と `wait` で見られる |
| 4 | requests | どの PC からでも回答や停止ができる |
| 5 | adopt | 止まった PC の job を拾える |

段階1だけを入れて段階2の前に2台を同時に動かすと、重複実行が起きる。段階1と2は同じリリースにまとめる。

## 段階1と2の実装で決めたこと

実装しながら設計を詰めた点を残す。

- **job claim はすぐには解放しない。** 段階1と2では job ブランチを複製しないので、他の node の `main` には動いている issue が queued のまま見えている。job claim だけが再実行を防いでいる。そこで持ち主は、issue の終わりを含む `main` が mirror に届いたのを確かめてから job claim と subject claim を消す (`ReleaseFinishedClaims`)。job が始まる前に stop された issue や、workflow が無くて failed になった issue の claim も、ここで消える。
- **claim を取った直後に mirror の `main` を読み直す。** 上の順序があるので、claim を取れた後に fetch した mirror の `main` には、前の持ち主が記録した job の終わりが必ず入っている。queued のままなら、その claim はサーバ自身のものになる。queued でなくなっていても claim はその場では手放さず、同期の `ReleaseFinishedClaims` に任せる。その場で手放すと、同じ node での `stop` の取り消しが mirror に届く前に sweep が claim を消し、他の node が issue を queued のまま扱えてしまう。
- **claim は mirror に push できてからローカルに書く。** サーバはローカルの claim だけを見て job を始めるので、ローカルにある claim は mirror でも確定している。解放はローカルの ref を消すだけにし、mirror の claim は次の同期で `SweepClaims` が lease つきで消す。mirror にあって自分の名前が入っているのにローカルに無い claim は、解放されたか、取得が途中で止まったものだからである。解放の後に同じ job が始まっても、ローカルに claim が無いので取り直しになり、新しい claim は sha が違うので sweep に消されない。取得と sweep は ledger 内の mutex で順番に行うので、push とローカルへの書き込みの間にある claim を sweep が消すことはない。
- **job claim を取るまで、issue については何も決めない。** workflow が無いときに issue を failed にするのも、claim を取った node だけが行う。2台が同時に同じ issue を failed にして `main` が衝突するのを防ぐ。
- **job を始めるための通信は `Pass` の外で行う。** 同期と、job を始めるための claim はバックグラウンドで動かし、終わったら loop を起こす。解放はローカルだけで済むので mirror を待たない。`Pass` の中で mirror と通信するのは worktree の claim だけである。そのため他の node から見て claim が消えるのは、次の同期 (約15秒後) になる。
- **job は、mirror の `main` を取り込んだ後にしか始めない。** claim を取った時点の mirror の `main` がローカルの `main` に入るまで待つ。他の node での前回の実行や retry を知らないまま job ブランチを切ると、step を最初からやり直し、最後の merge で衝突しうるため。
- **動いている job の claim は同期のたびに確かめる。** 共有前に始めた job には job claim が無く、`main` では queued のままなので、他の node が始めてしまう。サーバ起動時に加えて同期のたびに、ローカルの `jobs/*` のうち自分の claim が無いものの claim を取る。起動時に mirror に届かなかった場合も、動いているサーバに `norman mirror set` で共有を有効にした場合も、これで拾える。
- **node の名前が無い claim は取り直す。** 共有前に `norman retry` が取った subject claim には node が書かれていない。そのまま mirror に上げると、どの node からも他人の claim に見える。そこで取るときに、自分の名前で作り直す。
- **retry では subject claim を取らない。** 取ると retry した node の名前が入り、issue の affinity がその node を除いていると、どの node も始められなくなる。subject claim は job を始める node が job claim と一緒に取る。
- **`main` の merge が衝突しても、動いている job は止めない。** `main` を push しないだけにする。claim の解放も止まるので、他の node が同じ job を始めることはない。ただし新しい claim は取らない。mirror の `main` を取り込めない node では job を始められないので、claim を抱え込むだけになり、他の node が動かせる issue まで止まってしまうため。直し方は README に書いた (作業用の clone に両方を pull して解決し、`git push origin`)。
- **他の node が持つ job への操作は断る。** requests (段階4) が入るまで、`stop` と `retry` は mirror を fetch して job claim を確かめ、他の node のものなら断る。`answer`、`askback`、`tell` は「その node でやって」と node 名を出す。`stop` と `retry` は、ローカルの `main` を mirror の `main` まで fast-forward してから issue を変える。他の node で終わった issue を古い `main` の上で取り消すと、`main` の同期が衝突で止まるため。
- **push の競合に負けたことと、mirror に届かないことを区別する。** 広告された ref が push の途中で変わると、拒否するのは mirror 側で、git が出す文言は transport によって違いうる。そこで文言には頼らず、push が失敗したら mirror の ref を読み直して決める。claim なら、自分の commit があれば取れた、他の claim があれば負け、どちらでもなければ届かなかったとみなす。`main` なら、fetch し直して mirror の `main` が動いていれば負けとして取り込み直す。
- **claim の無い issue を `stop` するときも claim を取る。** queued の issue を他の node が claim して始めるのと、この node での取り消しが `main` 上で行き違わないよう、`stop` は job ブランチの無い issue を取り消す前に job claim を取る。claim を取った後に mirror を fetch し直し、その `main` に追いついてから取り消す。claim が空いていたのは、他の node が issue を終えて解放したからかもしれないため。claim は取り消しを含む `main` が mirror に届いた後、同期が解放する。
- **`main` 上の issue を変えるコマンドは、issue lock と job claim の下で動く。** `stop` (job ブランチの無い issue)、`retry`、`approve`、`clean` は、動いている間ずっと issue lock (ledger 内のロックファイル) を持ち、共有 ledger では job claim を取ってから mirror を fetch し直し、追いついてから `main` に commit する (`ops.underClaim`)。claim があるので、2台が同じ issue を同時に変えて `main` が衝突することはない。サーバは issue lock を待たずに取れたときだけ job を始め、`ReleaseFinishedClaims` も取れたときだけ claim を解放する。`clean` は `passMu` を commit と teardown の間だけ持ち、mirror と通信する間は持たないので、mirror が遅くても pass は止まらない。コマンドは issue lock を待つ間も Ctrl-C で止まる。これで、`stop` が job ブランチは無いと読んだ後に job が始まることも (#45)、コマンドが頼っている claim を同期が消すこともない。1台運用にも効く。
- **サーバは自分が取って確かめた claim でしか job を始めない。** `claimShared` が取り、`stillQueued` が確かめた claim だけを、サーバは自分のものとして覚える。`stop` が取った claim や、途中で止められた `stop` が残した claim では始めず、`claimShared` で確かめ直す (#46)。
- **job を動かした node を `issue.started` に記録する。** pane、worktree、job ディレクトリはその node にしかないので、`retry` は issue の affinity をその node に固定し、`clean` はその node 以外では断る。
- **pre-receive は、他の node が claim を持つ issue への手編集を断る。** ローカルに job ブランチがあるときと同じ扱いにする。ただし mirror の `main` を取り込む push は、人が衝突を直しているものなので通す。mirror の `main` と同じ内容になる変更も、mirror から来たものなので通す。
- **自分の node の claim で、ローカルに ref が無いものは取り直してよい。** 解放した直後で sweep がまだ消していない claim を、同じ node の別の job が取れるようにするため。`pushOutcome` は lease に使った値のままの ref を「負け」と数えない。
- **mirror からの fetch は ledger ごとに順番に行う。** 同じ追跡用 ref を2つの fetch が同時に書くと、mirror に届いていても片方が `cannot lock ref` で失敗する。fetch も、claim の取得と sweep も、プロセス内は mutex で、他のプロセス (CLI の `stop` など) とは ledger 内のロックファイルで順番にする。mirror に対する git は `LC_ALL=C` で動かし、拒否の判定が翻訳された文言で外れないようにする。
- **`main` を変えずに失敗したコマンドは、取った claim を mirror でもすぐに返す (`GiveBack`)。** 手元の ref を消して sweep に任せると、次の同期まで他の node がその issue に触れず、`main` が衝突している node では同期が来ない。Ctrl-C で止められたときも返す。
- **`main` を変えてから失敗したコマンドは claim を返さない。** teardown に失敗した `clean` がそうで、`issue.cleaned` が mirror に届く前に返すと、他の node が `retry` して `main` が衝突する。成功したときと同じく `ReleaseFinishedClaims` に任せる。
- **成功したコマンドの claim も、サーバが自分で確かめた claim でなければ解放する。** `ReleaseFinishedClaims` は、job ブランチの無い issue の claim を、サーバが始めようとしている claim (`shared.own`) を除いて、`main` が mirror に届いた後に解放する。queued の issue を空きの無い node で `approve` しても、空いている node が始められる。殺されたコマンドが proposed の issue に残した claim もここで消える。
- **既知の穴。** 同期を待って解放する claim (サーバ自身の claim、成功したコマンドの claim、commit の後に失敗したコマンドの claim) は、`main` が衝突している間は持ったままになる。衝突中はその issue を他の node に渡せない。
- **既知の穴。** `SyncMain` が失敗している間 (mirror に届かない、`main` が衝突している) は、claim の sweep と、動いている job の claim の取り直しも止まる。
- **既知の穴。** この変更より前に始まった job の `issue.started` には node が無いので、その `retry` と `clean` は動いた node に固定されない。
- **既知の穴。** mirror に届かない間、claim が要る step (worktree の取得や引き取り) は在席のまま待ち、その間 slot を使い続ける。
- **既知の穴。** claim と fetch のロックファイルは context を見ないので、他のプロセスが握ったままだと待ち続ける。
- **既知の穴。** 共有 ledger では、`retry`、`approve`、`clean` と queued の issue の `stop` は claim を取るため、mirror に届かないと失敗する。手元と mirror の `main` がそれぞれ相手に無い変更を持っている間も失敗する。多くは次の同期で解消するが、`main` が衝突している間は手でマージするまで失敗し続ける。
- **既知の穴。** issue lock は ledger 全体で1つなので、`clean` が遅い pane を閉じている間は、別の issue の `stop`、`retry`、`approve` も待つ。1台運用でも同じである。
- **既知の穴。** 同じ `node.name` を2台に付けると、互いの claim を自分のものと見なして消してしまう。名前は台ごとに変えること。
- **既知の穴。** `norman new` の「同じ workflow と subject の未完了 issue は1つまで」はローカルでしか確かめていない。2台で同時に同じ subject を起票すると issue が2つでき、subject claim のおかげで順番に、ただし両方とも動く。必要になったら、claim を取った後にもう一度確かめる形で塞ぐ。

## 検討して採らなかった案

- **全部の書き込みを mirror への CAS にする**。整合性は一番強いが、step を1つ記録するたびにネットワーク往復が入り、オフラインでは何もできなくなる。job ブランチは持ち主1人しか書かないので、そこまでの強さは要らない。
- **mirror を使わず node 同士で直接つなぐ**。PC 同士が互いに届く前提を置けない (片方が社内 NW、片方が自宅など)。両方から届く GitHub を仲立ちにするほうが確実である。
- **job ブランチを全 node から書けるようにする**。answer などを直接書けて手軽だが、持ち主の step 記録と毎回競合し、`Ledger.Commit` の再試行が mirror 越しになる。requests にして書き手を1人に保つほうが単純である。
- **止まった node の job を自動で引き継ぐ**。ノート PC を閉じただけで job が奪われ、開いたときに同じ worktree を2台が触ることになりうる。手動の adopt にとどめる。

## GitHub での検証結果 (2026-12-21)

使い捨ての private repo に対して、2つのローカル bare repo を node A と B に見立てて試した。どれも期待どおりだった。

| 試したこと | 結果 |
| --- | --- |
| `refs/norman/claims/*` を `--atomic` と `--force-with-lease=<ref>:` で作る | 作れる |
| 同じ claim を別の node が同じ方法で取る | 2つとも `stale info` で拒否される |
| 別の job claim と、取られている subject claim をまとめて取る | subject が拒否され、job claim も `atomic push failed` で作られない |
| lease なしの push で他人の claim を上書きする | `fetch first` で拒否される |
| 違う sha を期待値にして claim を消す | 拒否される。正しい sha なら消せる |
| `jobs/x` を `refs/norman/jobs/x` へ push し、続けて fast-forward で更新する | できる |
| 別の node が `+refs/norman/jobs/*:refs/norman/remote/jobs/*` で fetch し、mirror 側の削除後に `--prune` する | 取り込めて、削除も反映される |
| `refs/norman/*` が GitHub のブランチ一覧に出るか | 出ない (branches API は `main` だけ) |
| 分岐した `main` を push する | `non-fast-forward` で拒否される |

## 未決事項

- `refs/norman/*` の数が増えたときの fetch の重さ (作成と削除自体は GitHub が受け付けることを確認済み)
- 同期の間隔。fetch を何秒ごとにするか (案は 15 秒、失敗したら伸ばす)。`norman wait` の反応速度とのかね合い
- `main` の merge が衝突したときに、専用のコマンド (`norman sync` など) が要るか
- Herdr の toast をどの node で出すか。持ち主の node だけか、全 node か
- 既存の単一 node の ledger を複数 node モードに切り替える手順 (`node.name` を設定して再起動するだけで済むか)
