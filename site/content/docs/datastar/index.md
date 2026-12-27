---
title: Datastar notes
headline: Datastar 1.0.5 notes: symptoms, causes and fixes
summary: The Datastar behaviours that cost the lith projects time, each with what you see, why it happens, and what to do. Written against Datastar 1.0.5, the version the template and this site serve.
description: Datastar 1.0.5 behaviours that cost the lith projects time, in attributes, signals and morphs: what you see, why it happens, and what to do about it.
order: 4
---

lith ships two builds of Datastar 1.0.5 in `github.com/zweiundeins/lith/datastar`: the plain release, which the template serves, and Starbase's patched build with Rocket, which this site serves for its Starbase components. Most of what follows is plain Datastar behaviour that surprised someone; a few notes are about how a lith page uses it.

## Attributes

### An attribute with a hyphen where a colon belongs does nothing

**Symptom.** A form submits the old-fashioned way, as a GET with its fields in the address, or an input binds to nothing. The console stays empty.

**Cause.** Datastar 1 reads attributes as `data-<plugin>:<key>__<modifier>`: `data-on:submit__prevent`, `data-bind:email`. A hyphenated form such as `data-on-submit` names a plugin that does not exist, and Datastar ignores the attribute without an error.

**Fix.** A colon between the plugin and its key, two underscores before each modifier. A template test that looks for the right attribute names catches the slip before a browser does.

### A camelCase key binds a second, empty signal

**Symptom.** `data-bind:fullFare` binds an input, but the code that reads `$fullFare` sees nothing typed.

**Cause.** HTML lowercases attribute names, so the browser hands Datastar `data-bind:fullfare`, and the input binds a signal named `fullfare`.

**Fix.** Write keys in kebab-case, `data-bind:full-fare`, which Datastar turns into `fullFare`.

### data-on:load on a div never runs

**Symptom.** A stream opened with `data-on:load` never opens; other work started that way never starts.

**Cause.** `data-on:load` listens for the element's own `load` event, and only elements that load something fire it: an image, an iframe, a script, a stylesheet link. A div never does, and the page's own `load` event goes to `window`.

**Fix.** Open streams and start work with `data-init`, which runs when Datastar sets the element up.

### A data-init delay outlives its element

**Symptom.** Something happens after its element left the page: a message hides a later one early, a reveal ends too soon.

**Cause.** `data-init__delay` starts a timer that nothing clears: it fires even after its element is gone.

**Fix.** A timer that must end with its element is `data-on-interval__duration`, which Datastar clears when the element goes; its expression acts once and then does nothing.

### A regex in filterSignals needs its slashes

**Symptom.** An action stops working altogether, not only its filter.

**Cause.** `filterSignals` takes regular expressions as JavaScript literals. Without the slashes, the pattern is a bare identifier or a syntax error, and the whole expression fails to compile.

**Fix.** `{filterSignals: {include: /^_form\./}}`, slashes included.

### An apostrophe in copy breaks an expression

**Symptom.** One translation, or one message, makes an element's expression throw, and the element does nothing.

**Cause.** Copy that ends up inside an expression sits in a single-quoted JavaScript string, and a straight apostrophe in the copy, as in "don't", closes the string.

**Fix.** Keep copy out of expressions: put it in the element's text and show or hide it, or in a signal the server sets. Where it must sit in an expression, quote it from Go with a JSON encoder, or write the typographic apostrophe.

## Signals

### Signals that start with an underscore stay in the browser

**Symptom.** Every action sends the page's whole state: a long text being typed, a password, a list the page only displays.

**Cause.** An action sends every signal of the page, except those whose name starts with `_`.

**Fix.** Name view-only and ephemeral signals with a leading `_`: `$_pending`, `$_size`, the tab's id, what someone is typing. An action then names what it sends in its payload, as the board's actions do. A password lives in a `_` signal too, and only the login's action sends it.

### Assigning an object merges, and null deletes

**Symptom.** A signal holds keys that the code no longer sets, or an effect stops updating after the signal was cleared.

**Cause.** Assigning an object to a signal merges it into the signal, so keys are never removed, and `null` deletes the signal itself, which leaves every effect that read it stale.

**Fix.** Clear with `false` or `''`, never `null`. Keep maps whose keys come and go in plain variables, and expose what the template renders.

### An effect that writes a signal undoes every other write to it

**Symptom.** A signal the stream patches, or an action sets, snaps back at once.

**Cause.** An effect (`data-effect`, `data-computed` written by hand) that assigns a signal runs again whenever what it reads changes, and writes its own value over any other write to that signal, a signal patch from the server included.

**Fix.** Let each signal have one writer. React to a patch with `data-on-signal-patch` and a filter, not with an effect that writes the same signal.

### Reading a missing key creates it

**Symptom.** A map of ops such as `$_outcomes` fills with empty entries, or a check like `$_outcomes[op] === undefined` is never true.

**Cause.** Reading a key that a signal object lacks, such as `$_outcomes[op]`, creates it, with the value `''`.

**Fix.** Test with `''` rather than `undefined`, or keep such maps in plain variables, and create the entry when the op starts.

### data-bind on a custom element needs its signal first

**Symptom.** A web component's value never reaches its signal.

**Cause.** `data-bind` on a custom element only writes to a signal that exists. Datastar binds before the component upgrades, and finds nothing to write to.

**Fix.** Declare the signal with `data-signals` first, on the element or above it.

### A declared signal overwrites what was typed early

**Symptom.** On a slow link, someone fills in a form before the script has loaded, and the text disappears as Datastar starts.

**Cause.** The page declares the field's signal, `data-signals="{_name: ''}"`, and `data-bind="_name"` writes that value into the field. A browser that restores a form after a reload loses its text the same way.

**Fix.** For a text field or a textarea, leave the signal out of `data-signals`: `data-bind` then makes it from what the field holds. That works only while no expression before that `data-bind`, on the form or on the field itself, reads the signal: `<form data-class:ready="$_name">` creates it as `''`, and the field is emptied again.

A number field needs its signal, since `data-bind` makes 0 of an empty one: the field shows 0, sends 0 and passes `required`. Declare it from the field, `data-signals="{_age: document.getElementById('age').value}"`, which keeps an early number and leaves an empty field empty. The signal is then a string: compute with `+$_age`. The same declaration is the way out where an earlier expression reads the signal.

Start a flag that tells whether someone typed from the fields too. `e.value !== e.defaultValue` is right for text only; the template's `typedEarly` (`internal/views/expr.go`) compares every kind of field with a reset copy of itself. A custom element still needs its signal declared (see above).

## Morphs

### A morph resets what someone is typing

**Symptom.** A field loses its text, or a `<details>` closes, whenever a frame arrives.

**Cause.** A frame renders the region whole, and the morph makes the page match it: the server's HTML has the field empty and the `<details>` closed, and the morph resets attributes that the server did not render, including ones a signal set.

**Fix.** Keep fields out of regions the stream morphs, with their values in signals, as the board's add form is. A field that must sit in a morphed region gets `data-ignore-morph`. A `<details>` gets `data-preserve-attr="open"`, and an element whose attributes come from signals gets `data-preserve-attr` with their names.

### Keyed elements with Rocket components crash the morph

**Symptom.** A frame throws `Maximum call stack size exceeded`, or a `moveBefore` error, and the page stops updating.

**Cause.** Up to 1.0.4, Datastar's morph is not re-entrant, and a Rocket component renders while it is being connected. Elements with ids that hold Rocket components, and repeat or move, set off a morph inside a morph.

**Fix.** Use Datastar 1.0.5 or later, where every morph keeps its own state and a nested one gives the outer one its state back ([#1209](https://github.com/starfederation/datastar/issues/1209)). Both builds that lith ships are 1.0.5.

### A Rocket component does not load on the plain build

**Symptom.** A Starbase component stays an empty, unknown element, and the console says that the module `'datastar'` does not provide an export named `rocket`.

**Cause.** The template serves `datastar.PlainJS()`, the plain Datastar release, which has no Rocket. A component's bundle imports `rocket` from `'datastar'`, which the page's import map points at that file.

**Fix.** Serve `datastar.JS()` in place of `datastar.PlainJS()`: [Static files](/docs/guides/edge#static-files) shows the line. Load one of the two, never both: each is a Datastar of its own, with its own signals.

### Expressions on many repeated elements cost every frame

**Symptom.** Frames of a large list grow, and the page slows down as each frame lands.

**Cause.** Each expression is markup in every frame, and Datastar compiles it when the element arrives: 200 cards with three expressions each are 600 expressions per frame.

**Fix.** Put the behaviour on the container and read the item from data attributes, as the board does with one click handler on `#board` ([Pages and Datastar](/docs/guides/pages#regions-rendered-whole)).

### A view transition from the stream takes the page's clicks

**Symptom.** While a frame's view transition plays, buttons and links on the page do nothing.

**Cause.** A patch with `useViewTransition` (`sse.Patch{ViewTransition: true}`) runs a view transition of the whole document. It draws snapshots over the page, and events cannot target those, so until it ends Chromium gives every press to `<html>`. A view that animates a few times a second leaves the page dead most of the time.

**Fix.** Scope the transition with `ViewTransitionSelector` to the element that holds what moves, usually the one the frame patches. Datastar then calls that element's `startViewTransition`, and the rest of the page keeps taking clicks. Inside the scope nothing takes a press until it ends: the press goes to what lies beneath the scope, so a drag that starts there finds its target by position, as this site's shared board does. A browser without scoped transitions morphs at once, without the animation.

## Requests and streams

### The default retry leaves a page stale after a deploy

**Symptom.** After a deploy, open pages stop updating. Nothing shows it; a reload fixes it.

**Cause.** Datastar retries a request by its `retry` option. `'auto'`, the default, retries network errors only: it gives up at the proxy's 502 while no process listens, and never reopens a stream the server ended cleanly. Since 1.0.5, `retryMaxCount` counts every retry in the request's life, not only those in a row: a stream with the default 10 gives up for good at its tenth dropped connection, however long each one lasted.

**Fix.** Open streams with `retry: 'error', retryMaxCount: Infinity`. `'error'` also retries every answer from 400 to 599, so it carries the request through a restart, and asks again without end after a 400, a 401 or a 429, with `retrying` and `error` events each time. `'always'` reopens a stream even when the server ended it on purpose, and keeps a full server's 503s coming. An answer of 204, or a 3xx, stops every mode, which is how a server refuses a stream for good. A stream whose page must tell the person something, such as a session that ended, opens and renders it from a view. A tab that hides closes its `@get` stream, and opens it again when it shows, without `data-init` and without `retrying`: a page that must know when its stream connects again listens for `visibilitychange` as well ([Pages](/docs/guides/pages#op-ids-and-the-pending-state)).

### The server tells the page when to reconnect

**Symptom.** With `retry: 'error'`, a stream that the server ended cleanly still stays closed.

**Cause.** A stream that ends with a complete response is not an error, so no retry mode but `'always'` opens it again.

**Fix.** Open the stream with `data-init` on an element with an id, and pass that id as `live.Spec.Reconnect`. When the hub stops for a deploy, each stream's last event is `sse.Reconnect`, which replaces the element with a copy of itself; the copy's `data-init` runs again with its own options, and `'error'` carries the request through the restart. A stream the server ends for another reason, such as a newer stream of the same tab, stays closed.

### The element that reconnects does nothing else

**Symptom.** After a deploy, a page has a new tab id, or a signal it set up has its first value again.

**Cause.** Every deploy runs the `data-init` of the element that `Spec.Reconnect` names again.

**Fix.** That element opens the stream and nothing else. The tab's id and the page's signals live on another element, rendered once with the document.

### A refresh after a deploy overwrites the page's signals

**Symptom.** After a deploy, a page that `Spec.Refresh` brought up to date has a new tab id, its pending ops are gone, or it holds two streams.

**Cause.** The refreshed markup is morphed into the page, and a plain `data-signals` in it sets every signal it names again. An element whose attributes change runs its `data-init` again, and the stream's element inside the container opens a second stream. A build reported in the stream's URL changes the URL, and Datastar aborts the request in flight only for a new one to the same URL.

**Fix.** Keep the signals, `#ops` and the stream's element outside the container the refresh morphs, or declare signals there with `data-signals:x__ifmissing`, which adds a signal only where the page lacks it. Report the build as a signal that `filterSignals` names, which Datastar adds to the URL after it took the URL as the request's key, never in the URL the expression writes. lith skips a refresh whose markup holds the stream's element ([Pages](/docs/guides/pages#refreshing-a-page-after-a-deploy)).

### A reopened stream reports what the page said first

**Symptom.** After a deploy, a tab that was hidden is refreshed again every time it shows, though the first refresh patched `$_build`; or a page where the person typed is morphed instead of getting the notice.

**Cause.** Datastar 1.0.5 builds a `@get`'s headers once, as the expression runs. When it opens the request again by itself, a retry after the connection broke or a hidden tab shown again, it sends those same headers, but builds the URL and its `datastar` signals parameter afresh. A value reported in a header stays the one of the first request.

**Fix.** Report what changes (the build, whether the person typed, the assets version) as signals: `filterSignals: {include: /^_(build|dirty)$/, exclude: /(?!)/}`. The `exclude` is needed, since its default drops every `_` signal even when `include` names it. Read them with `sse.ReadSignals`, which reads a GET's query parameter. Only a value that never changes for the page, such as its path, may stay a header.

### A watchdog never sees the server's heartbeat

**Symptom.** A connection that went quiet without closing, after a laptop's sleep or a change of network, leaves the page frozen, and a watchdog written to catch it never fires.

**Cause.** The hub keeps a silent stream open with an SSE comment every 20 s, and Datastar never passes comments to the page.

**Fix.** Set `live.Options.HeartbeatSignal`: the heartbeat then patches that signal every 20 s, frames or not, and the page's watchdog opens the stream again when it stops changing ([Views and the hub](/docs/guides/views#the-heartbeat-and-the-pages-watchdog)).

### A new request cancels the one in flight

**Symptom.** Of a quick series of actions, a drag that paints pixels or two cards moved at once, some never reach the server, and their ops stay pending.

**Cause.** By default (`requestCancellation: 'auto'`), Datastar 1.0.5 cancels the request in flight with the same method to the same URL when another one starts, from any element of the page: the move of one card aborts the move of another.

**Fix.** Actions that must all arrive set `requestCancellation: 'disabled'`, every action that carries an op among them. Give each an op id, so a retried one runs once ([Commands](/docs/guides/commands#op-ids-and-retries)).

### @post returns a promise

**Symptom.** Code that chains on an action, `@post(...).then(...)`, works, and an unhandled rejection shows in the console when the connection is down.

**Cause.** In Datastar 1.0.5 an action such as `@post` returns a promise that settles after its `finished` event, and rejects (`FetchFailed`) after `retries-failed`. It is not documented, so it may change.

**Fix.** lith's template and recipes do not use it: they follow a request by its `datastar-fetch` events on `#ops`. An app that chains on the promise catches its rejection, and keeps its pending state on the events and the stream, not on the promise alone.

### A form request that never finishes

**Symptom.** An op posted from a form stays pending for ever: its request sent `started` and never `finished`.

**Cause.** With `contentType: 'form'`, Datastar 1.0.5 runs the form's `checkValidity` after it has dispatched `started`, and when the check fails it gives up without `finished` or `error`.

**Fix.** Give a form that posts an op `novalidate`, and check its fields in the expression before the action, or send a JSON payload, which the browser's own checks guard before the submit event ([Pages and Datastar](/docs/guides/pages#a-form-that-posts-an-op)).

### Signals arrive in the address or in the body, by verb

**Symptom.** A handler that reads the query string finds no signals in a `@post` or a `@query`, and one that reads the body finds none in a `@get`.

**Cause.** Datastar sends the signals, or the `payload` an action names, as the `datastar` query parameter for `@get` and `@delete`, and as a JSON body for every other verb, `@query` included.

**Fix.** Read them with `sse.ReadSignals(w, r, &v)`, which looks where the method puts them, and call it before `sse.Open`, whose headers discard the body (it then returns `sse.ErrBodyConsumed`). Pick the verb by what the request does: `@get` for streams and for reads whose signals are all `_`, `@query` for reads that send real signals (a search, a filter), `@post` for commands ([Pages](/docs/guides/pages#verbs-and-signals)).

### A stream opened with @query stays open in a hidden tab

**Symptom.** A page whose stream opens with `@query` keeps it, and its encoder on the server, while the tab sits in the background. A page that opens its stream with `@get` drops it there and opens it again when the tab shows.

**Cause.** Datastar's `openWhenHidden` defaults to false for `@get` only, which closes the request while the page is hidden. Every other verb defaults to true.

**Fix.** A stream that opens with `@query` sets `openWhenHidden: false`, unless it should run in the background.

### A page that falls behind its stream stops painting

**Symptom.** On a slow phone, a page with a busy stream shows frames from further and further back, a minute behind after a few minutes, while the server reports nothing wrong. In Chromium the page also stops painting for seconds at a time and ignores input; in Firefox it keeps painting, just as far behind.

**Cause.** Datastar applies every event of the stream, in order, as it reads them. When the main thread is slower than the stream, the frames queue in the browser, and the server's writes never wait: the buffers on the way hold minutes of a page's frames. Once the page is behind, every read in Chromium returns 2 MiB, the size of the pipe between its network process and the page: about 45 frames of the Game of Life, which Datastar applies in one task, 7 s of morphing at 150 ms a frame, with no paint between. A performance trace of the Game of Life with Chromium's CPU slowed 15 times shows it (2026-10-16, `bench/drift/RESULTS.md`): once the page was behind, every read was exactly 2,097,152 bytes, 45 frames, applied in one task of 7.2 s, and the page painted twice in 20 s. The first reads after the page falls behind are smaller, 370 KB to 1.1 MB. lith sends every stream with `Cache-Control: no-store`. Without it, Chromium passes the stream through its HTTP cache, and two or three reads can land in one task: the longest grew to 14.6 s, with 90 or 91 frames, against 7.8 s with `no-store`, and the page fell just as far behind. Keep `no-store`. Firefox keeps the frames in its parent process and hands the page one at a time, each in a task of its own. No browser API tells a page that it is behind its stream: Long Animation Frames report a frame after it painted, and a stream's response never ends, so Resource Timing never records it.

**Fix.** Load lith's `newest-frame.js` (`live.NewestFrame`) as a module after Datastar, through the import map that maps `'datastar'`, and put `data-newest-frame` on `<body>`. lith vendors the plugin's build from [datastar-attribute-newest-frame](https://github.com/mbolli/datastar-attribute-newest-frame), which has its source, its tests and a live demo. It holds the stream's patch events and applies only the newest frame of each view among those that arrived together, and after a batch it waits half as long as that batch took to apply, which gives Firefox the time to hand over what it holds. A page that keeps up applies every frame. When the page drops more than half of its frames for 3 s, the plugin dispatches `newest-frame-behind` on the stream's element, and again every 3 s while the page stays behind. The template's `<body>` posts it to `/pace` (`data-on:newest-frame-behind`): the server counts it with `live.Hub.Behind`, which tells whether real users fall behind ([Streams: counting the pages that fall behind](/docs/guides/streams#counting-the-pages-that-fall-behind)), and paces the stream by the page's acknowledgements (`live.Hub.Pace`), so that a slow page gets only the frames it applies, until it keeps up again ([Streams: pacing a stream by the page](/docs/guides/streams#pacing-a-stream-by-the-page)). Listen on `<body>`, where the event bubbles to, not on the stream's element: a `@post` from there would abort the stream's own `@get`. With `__reopen` the plugin also sets `$_slow` and opens the stream again; the stream's `@get` sends `Save-Data: on` while `$_slow` is true (`headers: $_slow ? {'Save-Data': 'on'} : {}`), and the server's `edge.SlowLink` gives it a slow stream of four frames a second, for good. That is not the default: a page only somewhat slow gets fewer frames from it than without it. Keep the stream's URL the same: Datastar cancels the request in flight only when the new one goes to the same URL, and a stream opened at another URL leaves the old one open, its buffered frames still arriving ([Streams: slow links](/docs/guides/streams#slow-links)).

### Elements patched from an action's answer get overwritten

**Symptom.** An action patches an element in its answer, and the next frame puts the old content back.

**Cause.** The next frame renders the same region from the database, and the frame wins.

**Fix.** An action answers 204, and the outcome arrives on the stream with the next frame, rendered from the state it changed. A validation message is an outcome too, in the tab's row. Signals in an answer are only for a navigation, such as the `_goto` after creating a board, which has no region to render into.

### An error's response body never reaches the person

**Symptom.** A rate limit, a refusal or a failed write answers 4xx or 5xx with a message, and the page shows nothing, or a generic error, or the message in a toast that looks different from every other outcome.

**Cause.** Datastar's `datastar-fetch` event of type `error` carries the status (`argsRaw.status`), never the body. The status is for the page's retry, not for the person.

**Fix.** Tell the person on the stream: an outcome the command records in the tab's row, or a notice with `live.Hub.Notify` for what no command decided, each with the op id that ends the pending state. The page uses its own words only for what the browser alone knows, a request without an answer (`retries-failed`) or a stream that does not connect ([Commands](/docs/guides/commands#outcomes-notices-and-the-pages-own-words)).

## Security headers

### Without 'unsafe-eval', the page does nothing

**Symptom.** The page renders, and nothing on it reacts, and no error says why.

**Cause.** Datastar compiles its expressions with `Function()`, which a Content Security Policy blocks unless `script-src` has `'unsafe-eval'`.

**Fix.** Keep `'unsafe-eval'` in `script-src`. `edge.DefaultCSP()` has it.

### An inline script needs the request's nonce

**Symptom.** An import map or another inline `<script>` does not run.

**Cause.** The policy allows scripts from the site's own files and, inline, only with the request's nonce.

**Fix.** Give the tag `nonce` from `edge.Nonce(ctx)`, which `edge.SecurityHeaders` sets for every request ([The request edge](/docs/guides/edge#security-headers-and-the-nonce)).

## Testing

### A test of the stream does not test the page

**Symptom.** Every Go test passes, and the page in a browser does nothing.

**Cause.** "The server sends the right bytes" and "the page works" are different claims. A Go test that reads the stream over HTTP proves the first only; attribute syntax, the CSP and the morph are the browser's.

**Fix.** Drive the page in a real browser and check its console: this site's tests run Chromium on every page, and among the projects starbase has its Chrome tests and kanban an end-to-end harness.
