---
title: datastar
headline: lith/datastar: Datastar, plain and with Rocket
summary: Holds two builds of Datastar, each one minified ES module: the plain upstream release, which lith's template serves, and Starbase's patched build with Rocket, which lith's site and pages with Starbase components serve.
description: Reference for lith/datastar: the plain Datastar release, which the template serves, and Starbase's patched build with Rocket, each with its integrity hash.
order: 8
---

Import path `github.com/zweiundeins/lith/datastar`. Generated from the doc comments in [datastar/](https://github.com/zweiundeins/lith/tree/main/datastar).

A program embeds only the build it calls for, 36 KB or 73 KB, and nothing else:

```go
static.Add("vendor/datastar.js", datastar.PlainJS())
url := static.URL("vendor/datastar.js")
```

A page with Rocket components, Starbase's among them, takes JS instead of PlainJS. The rest of the page stays as it is: JS has every plugin, action and export of PlainJS.

A page that pins a build gives its Integrity or PlainIntegrity in the script's integrity attribute, or in its import map's "integrity" entry when Datastar is imported. edge.Static serves both byte for byte, minified or not, so the hashes hold. VERSION beside the files says where they came from. lith's newest-frame.js is live's: live.Scripts and live.NewestFrame.

## Constants

```go
const Integrity = "sha384-AfXVdZ/qxhMEHK4Nz/pJT6jl9xm3HGMBLBtC9yRuU5A7AQtXHYC0x6ap034vDqBV"
```

Integrity is the subresource integrity of the build that JS returns, its SHA-384 as an integrity attribute or an import map's "integrity" entry takes it, for a page that pins the build, or an app that checks a copy it vendors.

```go
const PlainIntegrity = "sha384-I5ZBss7tGk4woQRId7UUph5fK/sRNd610VQSd68g7pwCBr4VnUB9GwSvBez2roGF"
```

PlainIntegrity is the subresource integrity of the build that PlainJS returns, in the form of Integrity.

```go
const PlainVersion = "1.0.5"
```

PlainVersion names the build that PlainJS returns: the upstream release v1.0.5, without Rocket and unpatched.

```go
const Version = "1.0.5+starbase.846b62d"
```

Version names the build that JS returns: Datastar v1.0.5 with Rocket and the patches in Starbase's patches/rocket, as Starbase's commit 846b62d vendors it. A bool prop reads as HTML's boolean attributes do, by presence: open="false" is open.

## Functions

### func JS {#JS}

```go
func JS() []byte
```

JS returns Starbase's patched build with Rocket, a copy of its own on every call.

### func PlainJS {#PlainJS}

```go
func PlainJS() []byte
```

PlainJS returns the plain upstream build, a copy of its own on every call.
