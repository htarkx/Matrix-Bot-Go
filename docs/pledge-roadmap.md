# pledge: what could come next

The `pledge` module reads the store, tells what changed and answers `s`
queries. This lists what [Pledge Watch](https://github.com/DieLaughing/pledgewatch) (AGPL,
Python, Discord/Fluxer) does beyond that and what it would take here. Nothing
below is planned; it is a menu. Sizes are rough Go line counts without tests.
File names refer to Pledge Watch's `pw/` package (read as of 2026-12-01).

Already recorded for later: every listing's lowest price seen and when
(`Ship.Lowest`, `Ship.LowestAt` in `pledge.json`), first and last seen.

## Worth doing

### 1. Watch list with mentions (~120 lines)

`watch <ship>`, `watch above:500`, `unwatch <ship|all>`, `watching` in the
query room. A change that matches a watch is pushed and mentions the admin;
everything else could then become `Post` (no push), so the room is quiet
unless something wanted happens. Name matching is a substring of the
normalized name (`norm`: lowercase, non-alphanumerics to spaces), so `idris`
covers every Idris edition. Price watches (`above:`) fire on new, back,
restock and price drops only (`_wants` in `commands.py`). Upstream caps a
person at 20 watches. Store watches in `pledge.json`.

Upstream pushes new/back/restock to a role and pings watchers for
new/back/restock/low/price (`WATCH_KINDS`).

### 2. Store query — done (v0.4.0)

Done as `s` (see the README), plus paints, gear, add-ons, game packages and
packs, `dc` (discounts) and `nw` (new). Not done: "did you mean" (upstream uses difflib
on whole names and single words; Go would need a small edit-distance
function).

### 3. Price history from our own log — log done (v0.4.1)

Every change is kept in `pledge-log.jsonl` (see the README); the lowest price
is also in `pledge.json`. Not done: showing it, e.g. a price line per
edition in `s <ship>` ("$400 → $360 (12-05, warbond) → $400") or the last
warbond price in change messages. Only knows what this bot has seen since
2026-12-01; upstream's longer history comes from the Star Citizen Wiki's
store records (see "Not worth it").

### 4. Upgrade (CCU) store (~220 lines)

`upgrades.py`. The upgrade store answers guests too, after a session dance:
load the store page for the `Rsi-Token` cookie, POST
`/api/account/v2/setAuthToken` and `/api/ship-upgrades/setContextToken`
(both `{}`), then GraphQL at `/pledge-store/api/upgrade/graphql`:

- `initShipUpgrade { ships { id name msrp skus { id title price available } } }`:
  every ship and the upgrade editions on sale (standard, warbond, …);
- `filterShips(fromId)` → `to(from:) { ships { id skus { id upgradePrice } } }`:
  what one ship can upgrade into and what each costs *from it*. Warbond
  upgrades often apply only from some ships, so the cost must come from here,
  not from subtracting prices.

Events: an upgrade edition comes in, comes back or gets cheaper (same short
read guards as ships, minimum 30 upgrades; the guest session lasts 30
minutes). Subscriber-only editions are listed to guests but not buyable
(skip titles containing "subscriber"). `watch from:<my ship>` then pings with
the exact cost from that ship. Traffic per read: one more session plus one
query; size not measured yet. Upstream posts upgrade events only to people
who asked (they are many).

### 5. Cheapest upgrade path (~150 lines, needs 4)

`plan <from> <to>`: the cheapest chain of upgrades on sale now. Upstream asks
`to(from:)` for every ship (~240 requests, 0.5 s apart, every 3 hours and 30
minutes after new upgrades appear) and the route is worked out in the browser
(`web/src/plan.jsx`). Here it could be on demand: fetch the edges lazily, run
Dijkstra on cost, cache for an hour. Mind RSI: a full map is 240 requests.

## Maybe

### 6. Ship Matrix and loaners — Ship Matrix done (v0.4.0)

The daily Ship Matrix read is done (roles, makers, sizes, "概念中", ships the
store never had in `s`). Not done: the status-change notice, loaners.

Upstream, `catalog.py`. Once a day: `https://robertsspaceindustries.com/ship-matrix/index`
(every ship that exists, with production status) and the Loaner Ship Matrix
(`https://support.robertsspaceindustries.com/api/v2/help_center/en-us/articles/360003093114.json`,
an HTML table in the article body). Gives:

- a status-change notice (in concept → flight ready);
- "预售" (pre-order) on new listings that are not flight ready, with what you
  fly until it is (loaners);
- names for ships not in the store, for `s` and "did you mean".

Upstream skips posting when more than 12 such changes happen in a day (RSI
reworked a page).

### 7. Ship modules sold alone — done (v0.4.0)

Add-ons (product 3) are read with everything else; Galaxy and Aurora modules
show up there and in a search for the ship. Not done: the modules inside a
pack (game items of kind `SHIPMOD`), so modular ships' packs can be told
apart.

## Not worth it in a chat bot

These feed Pledge Watch's website and are heavy to fetch:

- In-game side (`ingame.py`): aUEC buy/rent prices (UEX API), insurance claim
  and expedite times, weapons and DPS by seat (Star Citizen Wiki API, ~3 MB
  per page of 50 ships, ~500 KB per ship with hardpoints, plus scunpacked
  game files), the wiki's store price history.
- Cargo grids (`cargo.py`, sc-cargo.space), the patch a ship became flyable
  in, how RSI sells it (always / limited sales) and the gold standard list
  (`release.py`, starcitizen.tools wikitext).
- Website, wish lists and share links, "What's new" posts, year in review,
  December frost, per-server setup, the 75-server cap, Discord/Fluxer.

## Notes from building the base

- 2026-12-01: `/graphql` answered identically with a guest token, with a
  bogus one and with none. Prices depend on the caller's IP: $60.00 for an
  Avenger Stalker from Frankfurt, $64.86 (8.1 % VAT) from Switzerland.
- The store listing had 70 Standalone Ships items, none limited, all stock
  level "high". Levels seen upstream: high, low, none (`TyStockLevel`).
- Pledge Watch's lessons kept here: one bad read must not cause "gone" then
  "back" (two misses); a sale ending looked like an outage until a repeated
  shorter list was trusted (2026-11-27, the 10-Year editions); a burst of
  changes is one summary.
