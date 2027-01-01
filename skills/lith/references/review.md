# Review checklist

Run these against a project before a release, and on any change that touches
the database, a stream or a handler. Each line names what is wrong when the
pattern matches.

## Writes

- `rg -n '\.(Exec|ExecContext)\(' --type go -g '!*_test.go'`: every hit must
  sit inside a writer command (`Apply(tx *writer.Tx)` or a `writer.Func`), in
  a `w.Exclusive` fn, in migrations, or in a test. A store method that writes
  on its own is a second writer.
- `rg -n 'os\.(Remove|RemoveAll|Rename|WriteFile)\(' --type go -g '!*_test.go'`:
  side effects outside the database (files, mails, other services) run
  after the commit (`tx.AfterCommit`, or a job), so a command that fails
  loses nothing: a file deleted before a command that is then refused is
  gone for good. A call whose answer the command records (a checkout URL)
  may go first when what it creates does no harm if never recorded; a
  destructive one (a payment method deleted at the provider) is recorded
  first and runs after the commit.
- `rg -n 'sql\.Open\(' --type go` outside lith: a second connection that
  writes to the database file (one kept for a factory reset or an import,
  say) takes the write lock beside the writer, and a transaction
  on it past the busy timeout fails the writer's batches with `SQLITE_BUSY`.
  Pragma toggles, ATTACH, DETACH and VACUUM go in `w.Exclusive`, on the
  writer's own connection.
- `rg -n 'BeginTx\([^)]*nil\)|\.Begin\(\)' --type go`: a deferred
  transaction that reads and then writes can fail with `SQLITE_BUSY_SNAPSHOT`
  next to Litestream's connection; `busy_timeout` does not retry it.
- `rg -n 'SetMaxOpenConns\(1\)' --type go` outside lith: a pinned connection
  serialises writes but does not batch them, and reads queue behind it.
- A command that runs several autocommits (insert, then audit row, then
  publish) is not atomic. One command, one `Apply`, one savepoint.
- ``rg -n 'tx\.(Exec|Query|QueryRow)\((fmt\.Sprintf|"[^"]*" *\+|`[^`]*` *\+)' --type go``:
  SQL built at runtime in a command (an IN list with a mark per value) takes
  a place in the writer's statement cache for every text it makes. Run it
  through `tx.ExecUncached`, `tx.QueryUncached` or `tx.QueryRowUncached`, or
  with a ctx from `sqlite.Uncached`.
- `rg -n 'http\.(Get|Post)|smtp\.|\.Send\(' --type go` inside commands:
  network calls do not belong in the writer. Use `tx.AfterCommit`.
- ``rg -n -U -o -r '$1' '\*writer\.Tx[,)][^{\n]*\{[^\n]*?(?:\n(?:\t*[^}\t\n][^\n]*|\t+\}[^)\n][^\n]*|\t+\}|\t*))*?\n?[^\n]*?([\w.]+\.(?:Do|DoValue|Send))\(' --type go -g '!*_test.go'``:
  a writer called from a command body (an `Apply`, a `writer.Func`, a
  function that takes a `*writer.Tx`); each hit names the line where the
  body starts and the call. On the command's own writer `Do` never returns.
  On another database's writer the call commits apart from the command (no
  atomicity) and the batch waits for that writer's, so two databases that
  do it to each other deadlock. A command writes its own database; a
  follow-up in another goes through a row the other side picks up (an
  outbox and a relay). The pattern is a heuristic: it ends a body at a line
  that starts with `}` or closes a func literal with `})`, so it misses a
  call after a nested literal closes, and it reads examples in comments.
- `rg -n 'writer\.Once(Result)?\(' --type go`: `Once` and `OnceResult` keys
  are one namespace per database. Every key starts with who sent it
  (`sid + ":" + op`); a key from the payload alone lets a client that learns
  another user's op id turn that user's command into a no-op, or read its
  recorded result. `rg -n 'Once(Result)?\([a-z]+\.(Op|ID|Key)\b' --type go`
  finds the plainest case.
- ``rg -n -A4 '\.Do\(' --type go -g '!*_test.go' | rg -i 'publish|broadcast|emit\('``:
  a publish to the app's own bus after `w.Do` returns, for a change a
  command made, loses commit order, and publishes for a failed command when
  the caller ignores or races `Do`'s error. Publish in the command with
  `tx.Publish`, or use `tx.AfterCommit` for a side effect of that command.
  A publish tied to no commit (a signal for one tab, a tick, a notice after
  an `Exclusive`) is fine on the app's own bus. The pattern is a heuristic:
  it also matches the path of a file and a correct `tx.Publish` in a
  `writer.Func` passed to `Do`, and misses a publish more than four lines
  after `Do(`.

## Reads

- Render code queries through the transaction it is given. A render that
  opens its own transactions (one for the list, one per open dialog) mixes
  snapshots. (kanban's card dialogs did.)
- No `db.W` outside the writer and migrations; `db.R` opens the file
  read-only (`mode=ro`) and is `query_only`, so a write there fails loudly,
  even after a `PRAGMA query_only = 0` in the text. It can still `ATTACH`
  another file and write that one: no SQL text from outside, ever.
- ``rg -n 'Query(Row)?Context\(ctx, (fmt\.Sprintf|"[^"]*" *\+|`[^`]*` *\+)' --type go``:
  SQL built at runtime on the read side takes a place in a read
  connection's statement cache, or a render worker's, for every text it
  makes, and pushes out the statements that repeat. Run it with
  `sqlite.Uncached(ctx)`.
- Every list a view renders has a bound (`LIMIT`, a window, a page), and its
  query an index: `EXPLAIN QUERY PLAN` shows no `SCAN` of a table that grows,
  nor `USE TEMP B-TREE` over many rows. A view renders again on every commit
  that touches its topics, so its cost grows with the table and the traffic.
- `rg -n 'Unwatch\(' --type go`: a view swapped for another on navigation
  (a key that carries the route) can be one view keyed by the tab that
  declares its route's topics with `live.Depends`.

## Events

- `rg -n 'events\.(Load|Since)\(' --type go -g '!*_test.go'`: a render that
  loads a stream, or reads the log from its start, grows with the history.
  Render from a projection; a feed reads `Since` from near the end.
- `rg -n '(INSERT INTO|UPDATE|DELETE FROM) lith_(events|event_state|event_kinds|projections)' --type go`:
  only `lith/events` writes its tables (`Execute`, `Append`, `Forget`,
  `Prune`, `Compact`, the Runner). A write of the app's own skips the version
  check, the state row and the projectors.
- A projector with `Tables` writes only those tables: a rebuild runs its
  handlers over every event again, and a write anywhere else happens twice.

## Requests

- GET handlers never write: no session rows, no events, no counters per hit.
  Crawlers multiply them. A view that must count as seen (the terms read,
  news shown) is a command the page posts from a `data-init` once its
  stream is open.
- `rg -n 'http\.Error\(' --type go -g '!*_test.go'` in actions: a 4xx or
  5xx body with text for the person (a validation message, "too many
  requests", "restarting", `err.Error()`) never reaches them, since
  `datastar-fetch` carries the status alone. What the person caused is an
  outcome in the tab's row (204); what no command decided is a notice
  (`hub.Notify`); both with the op id. Bare statuses for machines (a body
  that does not parse, an id no page holds). A document's own error page is
  fine. `rg -n "\['error'|argsRaw\??\.status" -g '*.go' -g '*.templ' -g '*.js'`:
  a page that reads an error status. Right only in the op tracking: a 4xx
  other than 409 and 429 comes without a notice, so the page ends the
  waiting op in its own words. An op that ends on a 409, a 429 or a 5xx
  (its notice, or the reconnect that decides, is on the way), or a message
  worded from a status, is where the stream should have told it. Otherwise only `retries-failed` and a reconnected stream without
  the op's ack end it on the page, never a timer.
- `rg -n 'Status(InternalServerError|BadGateway|ServiceUnavailable|GatewayTimeout)\b' --type go -g '!*_test.go'`:
  the op tracking leaves an op that ends on a 5xx to its notice, so every
  5xx an action answers, before its command too (a session that cannot be
  read, a provider that is down), sends one first. A 503 because the hub
  stopped is covered by `Stopping`. The hits are a map (documents,
  webhooks and APIs answer 5xx without a notice), not a list of findings.
- `rg -n 'aria-busy' -g '*.css'`: every action shows its pending state,
  not only to screen readers, and only after about 200 ms
  (`transition-delay` or `animation-delay` on the `aria-busy` style), so an
  op acked within a tick does not flicker. Work that may run longer than a
  few seconds (an import, an export, a bulk change, a call to another
  service) reports progress from rows a view renders, how far and of how
  much, not a spinner: its command acks the acceptance at once. A command
  that only wakes a job refuses, with the reason, when the job would not
  run. ``rg -U -o --no-filename '<[a-z][a-z0-9-]*\b[^<>]*aria-busy' -g '*.templ' -g '*.go' | rg -o '^<[a-z][a-z0-9-]*' | sort | uniq -c``
  counts the kinds of element the templates mark busy: each (a select, a
  checkbox, a file input, a custom element) needs its own style, and on a
  custom element's host the style reaches the visible control
  (`::part(trigger)`). An action started from a dialog that closes shows
  its pending state on the control that stays. A bound `aria-busy` needs
  `data-preserve-attr="aria-busy"` in a region a frame morphs, and a test
  holds a real op to see it: `data-attr` puts back a value set by hand.
- `rg -n '\b(alert|confirm)\(|showModal\(|<dialog|\b(show|open)(Alert|Modal|Dialog)\w*\(|(^|[^.\w])notify\(' -g '*.go' -g '*.templ' -g '*.js'`:
  a dialog that reports ("Saved", "Something went wrong"): `alert()`, a
  `confirm()` that only reports, a `<dialog>` with `showModal()`, and the
  app's wrappers (a `notify()` or `showAlert()` helper). A dialog only
  asks; a refusal goes inline, a notice or what happened elsewhere in a
  toast (recipes.md, Which feedback to give).
- `rg -n -i 'toast.{0,60}(saved|added|updated|created|deleted|moved)' -g '*.go' -g '*.templ' -g '*.js'`:
  a toast that repeats what the re-render shows where the person acted.
  A heuristic: look for a change the page shows already.
- `rg -n -i '(modal|dialog|sheet|drawer|panel).{0,40}(close|hide)|open\s*=\s*false|\.remove\(\)' -g '*.go' -g '*.templ' -g '*.js'`:
  every command that writes names how the person sees its result: a
  re-render in place, an outcome, or a navigation (recipes.md, Which
  feedback to give, rule 1). A form that keeps its values, a panel that
  closes or an item that disappears says nothing. A heuristic: look at each
  action whose only answer is one of these, a map for reading the
  action handlers rather than a list of findings. A confirm dialog before
  a removal asked; the removal still says it is done. A change the person
  cannot tell from the old value (a rotated token), or an op that may leave
  the view as it was, confirms in a slot of its own.
- ``rg -n -U 'role="(status|alert)"[^>]*data-show|data-show[^>]*role="(status|alert)"' -g '*.templ' -g '*.go'``:
  a status or alert region shown with its text is often silent to a screen reader.
  The region is on the page, empty, and the text is written into it
  (recipes.md, Saved state and live regions). A region a frame inserts
  with its text inside is the same mistake, which no pattern finds.
- An e2e test of each action whose frame removes or replaces its control
  asserts that `document.activeElement` is not `<body>` and lies inside the
  region that shows the outcome, and that the outcome's text is inside the
  viewport at phone width (its `getBoundingClientRect()` within
  `innerHeight`). A re-render a screen away is not "where the person
  acted" (recipes.md, The focus after a frame).
- `rg -n 'strconv\.(Atoi|ParseInt|ParseFloat)\(' --type go -g '!*_test.go'`:
  bad input a person can type is a refusal at the field (rule 2), never a
  400 or a 500. Range, format and order are checked before anything is
  written, and an empty number field means "not set", not 0; where a
  number is required, the refusal says it is missing, not out of range.
  The hits are a map for reading the handlers, not a list of findings.
- `rg -n 'http\.Redirect\(' --type go -g '!*_test.go'`: a failure never
  looks like success. No redirect or 204 on the success path after a write
  that failed, and no plain-text or English error body for a person.
  Deleting what the page is about, or ending the person's own access to it
  (leaving a group, withdrawing a request, stepping down from a role),
  leaves the page, for its list, with an outcome that says it is done,
  never on a "not found". A row removed from a list on a page that stays
  gets a toast naming it, or a done line, and the focus moves to the list.
  The hits are a map, not a list of findings.
- `rg -n 'multipart\.NewWriter|url\.Values\{' --type go -g '*_test.go'`:
  a handler test sends the body the browser sends: Datastar's signals as
  JSON, or a form in the encoding the page really uses. A test in another
  encoding passes while every real save fails. The hits are a map, not a
  list of findings.
- `rg -n 'r\.Header\.Get\("X-(Real-IP|Forwarded-For)"\)' --type go`: client
  IPs come from `edge`, which trusts those headers only from the local proxy
  and takes the last X-Forwarded-For address before X-Real-IP. The proxy must
  set X-Forwarded-For (Caddy's `reverse_proxy` does by default, nginx with
  `$proxy_add_x_forwarded_for`). Caddy passes on an X-Real-IP the client sent
  unless the site block sets it, so a check that believes X-Real-IP first can
  be dodged. A proxy on another host or a container bridge counts only
  through `edge.BehindProxies` around the server's handler (the template's
  `-trusted-proxies`): every address in its list can name any client, so it
  lists the app's own proxies and nothing others share. An app that no proxy
  stands in front of (its own public port, a "proxied" flag turned off) wraps
  its handler in `edge.NoProxies`, or any local process names any client over
  loopback; it replaces a hand-written filter that deletes the headers.
- `rg -n 'http\.Server\{' -A12 --type go`: the public server sets
  `MaxHeaderBytes` (32 KiB) and serves `edge.BoundWrites(ln, 0)`, with
  `edge.InFlight` around its handler. Without them a few hundred requests
  with 1 MB of headers, or clients that never read their page, take the
  unit's memory.
- `rg -n 'URL\.Path|RequestURI' -g '*.go' -g '*.templ'`: no page repeats the
  request's path, a 404 page's canonical link included.
- `rg -n 'IPAddressAllow=.*localhost|PrivateNetwork' deploy/`: the unit does
  not reach the host's loopback, where Caddy's admin API listens. Its metrics
  come in through a `.socket` unit.
- `rg -n '\.Allow\((edge\.SessionID|sid\b|v\.Session)' --type go`: a
  session id is no limiter key on its own. A client mints a new one with
  every request that sends no cookie, so each limit by session needs a limit
  by `edge.ClientKey(r)` before it on the same route.
- `rg -n 'Handle\("GET /static/"' --type go`: static files are mounted
  outside `edge.Sessions`, which mints a cookie for any request without one:
  a `Set-Cookie` on a public, immutable answer goes to everyone a shared
  cache hands it to.
- A page that renders a secret of the user (a token, an address) beside
  input the request reflects, compressed, leaks it to BREACH: send it with
  `Cache-Control: no-transform`, which `edge.Compress` honours. lith's
  sessions live in the cookie and its CSRF check in headers, so the template
  has nothing to leak.
- Every non-GET route passes the CSRF middleware; exemptions are listed.
- Every route that changes data checks authentication and membership.
- `rg -n 'edge\.NewWindow\(' --type go`: a limit promised to people, such as
  five messages an hour, is `edge.NewSliding(5, time.Hour)`. A fixed window
  lets up to twice as many through around the edge between two windows, and
  a bucket (`NewLimiter`) gives tokens back as time passes.
- `rg -n 'datastar\.JS\(' --type go` in an app without Rocket components
  (`rg -l "rocket\(" -g '*.js' -g '*.ts' -g '*.templ'` finds none, and no
  component comes from Starbase): `datastar.PlainJS()` is 12.8 KB under brotli
  instead of 23.5.

## Streams

- `rg -n 'datastar\.NewSSE|WithBrotli\(' --type go`: streams outside
  `lith/live` lack the tick, the frame dropping and the window settings;
  `WithBrotli` without `WithBrotliLGWin` keeps a 4 MiB window (9.9 MiB of heap
  per stream measured).
- Every stream counts against a cap, every network write has a deadline, and
  shutdown cancels stream contexts. A slot or lock held across a network
  write lets a few stalled clients stop every stream.
- `rg -n 'live\.Spec\{' --type go`: a public stream sets `Client:
  edge.ClientKey(r)`, or one address holds every place under `MaxStreams`
  with idle streams, and keeps the budget's compressed tiers while later
  pages go out uncompressed (`Options.MaxStreamsPerClient`, 16).
- A view that many people watch is one view, keyed by what it shows, with
  what is personal in the tab's own view: the hub then renders and compresses
  it once for all of them (`references/performance.md`). Look for a tab or
  session id in the key of a view whose HTML is the same for everyone, and for
  a `WriteTick` that adds to every frame without need.
- A view's Render returns `[]byte`. The hub hashes such a frame, so that an
  unchanged one is not sent, and can compress it once for all viewers; any
  other type gets neither. A typed frame whose `Write` or `WriteTick` sends
  each stream only the parts it lacks is no finding: it trades both for smaller
  patches. Where hundreds watch such a view, measure it against one `[]byte`
  frame with the app's load test: CPU, bytes and the browser's morph.
- The process has a memory limit the hub can see: `GOMEMLIMIT`, a limit on the
  container or unit, or `sse.BudgetOptions.Limit`. Without one the streams'
  budget takes a quarter of the machine's memory, and the hub logs a warning
  at start (`live: no GOMEMLIMIT`).
- An action that stores tab state checks that the tab's stream is open
  (`live.Hub.HasStream`, or the session that opened it) before the command:
  otherwise each made-up tab id is a row.
- `rg -n "retry: '(always|auto)'|@(get|post)\('[^']*(stream|sse|live)" -g '*.templ' -g '*.go'`:
  a page's stream opens with `retry: 'error'` from an element whose id is the
  stream's `Spec.Reconnect`. `'auto'` (the default) leaves pages stale after
  a deploy; `'always'` also reopens streams the server ended on purpose.
- `rg -n 'Refresh:' --type go`: a stream with `Spec.Refresh` morphs a
  container that holds neither the stream's element nor the page's
  `data-signals`, and returns a notice instead of a morph when the page is
  `Dirty` or its assets version differs.
- `rg -n 'BaseContext' --type go`: the server's BaseContext must not end
  with the signal. Request contexts would end before the hub stops, the
  streams would end without sse.Reconnect, and Chrome takes a cut stream for
  a clean end, so even retry 'error' does not reopen it. Stop the hub first;
  give the server `context.WithoutCancel`.
- Tab state lives in SQLite, not in a map in memory: `rg -n
  'map\[string\]\*?[tT]ab' --type go`. A deploy loses the map.
- Does every view key contain everything its Render filters by? A Render
  that filters by the person, a role or a filter the page sent, under a
  key without it, leaks: views with equal keys are one view, rendered by
  the definition the first watcher gave, so everyone else on the route gets
  that person's data. In a shared database the key carries the person
  (`pages:<space>:person:<id>`), never the route alone.
- A view whose access check fails while the page is open (a role taken
  away, a membership ended) renders what a reload would render for that
  person, as standing state, never the empty model of a page that still
  looks like theirs.
- Every view names its topics, and every command touches the topics it
  changes. A command that touches nothing leaves pages stale; a view that
  listens to `all` re-renders on every commit, and so does one on a level
  above many topics, such as `board` above every `board:<id>`. An id from
  outside the app goes into a topic through `live.Topic`.

## Schema

- `rg -n 'uuid\.(New|NewString)|ulid\.Make' --type go` and `rg -n 'TEXT
  PRIMARY KEY' -g '*.sql'`: random keys scatter inserts over the B-tree
  (Anders measured UUIDv4 keys 14 to 16 times slower at 10 million rows).
  Prefer `INTEGER PRIMARY KEY`; time-ordered ids are acceptable; random
  tokens go on small tables, and a bulk insert sorts its batch by key first.
- Every table that grows has a retention rule and a sweeper that is actually
  started.

## Operations

- Backups: Litestream with a restore check, or `VACUUM INTO` on a timer. A `cp`
  of a WAL database is not a backup.
- The key on the server can delete the replica. Data that must survive a stolen
  key needs a bucket with Object Lock or versioning, a second key that may
  only read versions, and one rehearsed restore with `Config.AsOf`.
- One owner for checkpoints: Litestream when it is attached, else the writer.
- Migrations: numbered files, `user_version`, one transaction each; two trees
  must never reuse a number for different contents.
