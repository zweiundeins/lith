// Package lith (Linear writes, Immediate mode, Ticks, Hypermedia) is a
// runtime for Go, SQLite and Datastar apps: one writer for
// SQLite that batches commands, a read pool, a render loop that renders each
// changed view once per tick, and compressed SSE streams that send the
// newest frame.
//
// The packages are used together but imported one by one:
//
//	sqlite    open one database file as a write connection and a read pool
//	writer    the single writer: Send, Do, batches with a savepoint per command
//	events    event streams, deciders with a state row, projections and rebuilds
//	live      topics, the tick, render workers, shared views, stream mailboxes
//	sse       Datastar events on compressed streams, within a memory budget
//	edge      request edge: sessions, CSRF, client IP, CSP, compression, limits
//	mail      write a mail and send it over SMTP
//	mail/outbox  a durable queue of mails, written by commands, with retries and limits
//	datastar  two builds of Datastar: the plain release and Starbase's, with Rocket
//	loadtest  in-process load tests without HTTP
//	tenant    one open value per key (a database per account), evicted at a soft cap
//	dbmetrics statement timing and the slow-query log, reported to an Observer
//
// Four are modules of their own, so that projects without them never pull in
// their dependencies:
//
//	backup          Litestream replication to S3: restore, attach, verify, retention
//	prom            the writer's, the hub's, the streams' and the event store's numbers for Prometheus
//	dbmetrics/prom  the Prometheus Observer for dbmetrics
//	minify          JavaScript and CSS minified for edge.Static
package lith
