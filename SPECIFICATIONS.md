# SPECIFICATIONS

This document is a precise, implementation-level specification of what
`sldownloader` does: its interface, its external data sources, its
processing pipeline step by step, and its output format. It describes
behavior as implemented, including edge cases and quirks that are easy to
miss on a casual read of the source. It is not a tutorial — for that, see
[README.md](README.md). For contribution/workflow guidance, see
[AGENTS.md](AGENTS.md).

Function names refer to the Go files in the repository root, all
`package main`; AGENTS.md §3 lists which file holds what.
Every PR that changes behavior described here updates this document too
(AGENTS.md §8), so a mismatch with the code is a bug in one or the other.

---

## 1. Purpose

Given a Secret Lair Drop product page (or a range of them, discovered via a
catalog listing), produce a plain-text decklist file per product, listing
each card's name, quantity, and Scryfall collector number in the `SLD` set,
formatted for direct use in
[taw/magic-preconstructed-decks](https://github.com/taw/magic-preconstructed-decks)
under `data/sld/sld/`.

---

## 2. Command-line interface

```
sldownloader [-page N] [-ocr] [URL ...]
sldownloader -version
```

| Flag/arg | Type | Default | Meaning |
|---|---|---|---|
| `-page` | int | `-1` | Starting page for catalog-crawl mode. `0` starts from the very beginning of the catalog. A negative value (the default) means "not set." |
| `-ocr` | bool | `false` | Force an OCR pass even when the Scryfall edition match succeeds. OCR still only fills in cards that don't already have a number from the edition match (see §5.3) — it never overrides an already-matched number. |
| `-version` | bool | `false` | Print `sldownloader <version>` and exit `0` without fetching anything. The version is the module version Go stamps into the build, which names the commit (eg `v0.0.0-20261001113826-4d78459cd2c3+dirty`); a build whose version does not carry the commit, like a `(devel)` build, gets the commit appended. Every other run logs the same line to stderr first, so a CI log shows which commit ran. |
| positional args | `[]string` | none | One or more explicit `secretlair.wizards.com` product page URLs. When present, these are processed **instead of** catalog-crawl mode, regardless of `-page`. |

### 2.1 Mode selection

- **Explicit-URL mode**: triggered by any positional argument(s). `-page` is
  ignored entirely in this mode. Every URL argument is processed (not just
  the first); the per-card decklist for each is printed to **stdout** (no
  file is written — see §6.2). The process exit code is `1` if *any* URL
  failed to scrape or dump, `0` otherwise; all URLs are attempted regardless
  of earlier failures.
- **Catalog-crawl mode**: triggered when there are no positional arguments.
  Requires `-page >= 0`; if `-page` is left at its default (`-1`), the tool
  logs `"Missing starting -page argument"` and exits `1`. See §4 for the
  crawl algorithm and §4.2 for what it prints for the daily workflow.

---

## 3. External data sources

| Source | Protocol | Used for | Client |
|---|---|---|---|
| Scalefast Store Search API | JSON, paginated, no auth (`scalefastURL` in crawl.go) | Enumerating Secret Lair catalog products in catalog-crawl mode | `httpGet` (§3 below) |
| `secretlair.wizards.com/.../product/<id>` | HTML | The actual card list, title, and image gallery for one product, and the gallery images OCR reads | `httpGet` |
| `scryfall.com/sets/sld` | HTML (scraped, **not** the JSON API) | The list of `(edition title, prebuilt search URI)` pairs used for the primary name-matching pass | `httpGet`, once per process run |
| `api.scryfall.com` | REST/JSON, via [go-scryfall](https://github.com/BlueMonday/go-scryfall) | Card search/validation: resolving an edition's card list, and validating OCR/backfill guesses; once per run, the full card-name catalog that protects real names from `cleanLine`'s cuts (§9.5) | Single shared, lazily-constructed client rate-limited to 2 req/s with no burst (`getScryfallClient`) — see §9.2 |

None of these integrations use authentication. None but the Scryfall REST
API client has explicit rate limiting applied by this tool.

Every fetch outside the Scryfall API goes through `httpGet`, which uses one
shared `retryablehttp` client (`httpClient`, built by `newRetryClient`)
for the whole run:
- it sends the Chrome browser User-Agent (`userAgent`):
  `Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36`.
  This is uniform across product pages, images, the catalog and scryfall.com
  pages to avoid host-specific overrides. The separate Scryfall API client
  retains its application User-Agent (§9.2);
- each attempt times out after 60s (`requestTimeout`), and
  `retryablehttp` retries up to four times;
- its backoff (`cappedBackoff`) never waits longer than `RetryWaitMax`
  (30s) between attempts, even when the server's `Retry-After` asks for
  longer — Wizards answers some product pages with a 503 and
  `Retry-After: 3600`, which the library's `DefaultBackoff` would wait out
  in full before each retry;
- any status outside 2xx is an error (`GET <url>: 404 Not Found`), so an
  error page is never parsed as a product page or catalog;
- it logs to stderr only retries: the status that will be retried
  (`GET <url>: 503 Service Unavailable`), then the retry itself
  (`Retrying GET <url> (attempt 2)`). A successful request logs nothing,
  and a status that is not retried, such as a 404, is reported once,
  through the error above. The status of a last, failed attempt is
  logged as well, since the library's `giving up after N attempt(s)`
  error does not include it.

---

## 4. Catalog-crawl algorithm (`run()`, no positional args)

```
crawl(pageOpt):
  known := knownProducts(".")         # §4.3; unreadable directory: exit 1
  for page := pageOpt; ; page++:
    if interrupted: record "interrupted" on this page, STOP
    resp, err := getProducts(page * 50)   # Scalefast API, 50 items/page
    if err: record a failure for "catalog page <page>", STOP
    if resp has zero products: STOP
    lastPage = page
    for each product in resp.Products:
      if interrupted: record "interrupted" on this page, STOP
      if any of product.Descriptions[*].Title matches the skip list (§4.1):
        print `"<title>",<releaseDate>` to stdout, skip this product
        continue
      if product.ProductID is in known: count it known, continue  # §4.3
      scrape & dump productURL + product.ProductID (§5, §6)
        on error: record a failure for this product, continue
        on success: count one decklist written
    if resp.Total > 0 and (page+1) * 50 >= resp.Total: STOP  # last page
  nextPage = lastPage (pageOpt if no page had products),
             lowered to the page of the first failure

print one "FAILED <failure>" line per failure    # see §4.2
print "NEXT_PAGE=<nextPage>"
exit 1 if nothing was written or known and something failed,
       or there were no products at all, or interrupted; else 0  # see §7
```

"Interrupted" means SIGINT (Ctrl-C) or SIGTERM (a cancelled CI job):
`run()`'s context is cancelled, any fetch or Scryfall wait in flight
returns `context canceled` (failing that product), and the crawl stops at
the next product with `FAILED interrupted: context canceled`, so
`NEXT_PAGE` resumes on that page. A second signal kills the process
outright. Explicit-URL mode stops at the next URL and exits `1`.

The loop lives in `crawl`, which takes the catalog fetch (`catalogFunc`,
`getProducts` in a real run) and the scrape-and-number step (`scrapeFunc`,
`scrapeProduct` with the run's Scryfall editions and card names) as
parameters, so tests drive it with a fake catalog and fake products. The
catalog's `total` ends the crawl on its last page without fetching an
empty one, and keeps a catalog whose pages never run dry from looping;
with no `total` (`0`), the first empty page ends it. Where the next run
starts is decided by `crawlReport.resumePage`, a pure function of the
start page, the last page with products and the failures recorded, unit
tested without the network.

`product.ReleaseDate` (an RFC3339 timestamp in the Scalefast response) is
formatted as `YYYY-MM-DD` and passed through as the `// DATE:` line in the
output file (§6.1).

### 4.1 Skip list

A product is skipped (never scraped) if **any** of its `Descriptions`
entries — across all languages present in the API response, not just
English — has a `Title` that matches any of the following (case-sensitive,
exact strings as they appear in `crawl.go`):

- one of these **words**, on word boundaries only (`skipWordRegexp`), so
  that eg `SP` never matches inside "SPONGEBOB" or `JP` inside "JPEG":
  `Bundle`, `BUNDLE`, `Japanese`, `JP`, `SP`;
- `Secret Lair` anywhere together with the **word** `Deck`
  (`skipDeckRegexp`): Commander Decks and the Dandân Deck, but neither
  "Star Trek: Lower Decks" nor a longer word such as "Deckbuilders";
- one of these **phrases** anywhere (`skipPhrases`):

```
Festival in a Box, Transformers TCG, DRAGON’S ENDGAME,
They're Just Like Us but, Heads I Win, Tails, Deluxe Collection,
Heroes of the Borderlands, Welcome to the Hellfire Club,
D&D Sapphire Anniversary, Fan Merch, 30th Anniversary Edition,
Countdown Kit, The Zeta Set
```

A product is also skipped, and printed the same way, when it is Chaos
Vault goods rather than a drop of cards (`isMerch`): its
`cf_kw_product_type` custom field holds `CHAOS_VAULT` but neither `FOIL`
nor `NON_FOIL`. Every Chaos Vault drop of cards carries one of those two
finish flags; the Brain Dead hat, the Mood Swings deckbox and a Duel
Masters booster box carry neither, and would otherwise be scraped into a
one-line decklist made of the product's own description. Scalefast sends
`custom_fields` as an object, or as an empty array (`[]`) on a product
without any, as on every drop released up to 2023 and some from 2024; such
a product has no flags and is never skipped by this rule.

A Dungeons & Dragons book or set is skipped and printed the same way too
(`isDungeonsAndDragons`): the store lists those in their own sections,
whose names (`categories[].categoryName`) start with `bu- D&D`, eg
`bu- D&D. Atlas` or `bu- D&D Nikola`, where every Secret Lair drop sits
under a `bu-SL.` or campaign section.
Such a product, eg "Heroes of Faerun", has no card list, so scraping it
would fail on every run and hold `NEXT_PAGE` at its page.

This list encodes accumulated exclusions for non-card-decklist product
types (bundles, foreign-language SKUs, non-SLD tie-ins, booster-style
products) that would either fail to parse meaningfully or don't belong in
the target decklist format.

### 4.2 The resume-page contract with CI

After crawling, catalog-crawl mode prints to stdout, after the skip-list
lines (§4.1):

- `FAILED <failure>`, one line per product or catalog page that failed,
  e.g. `FAILED Secret Lair x Lofi Girl: Beats to Cast To
  (https://secretlair.wizards.com/us/product/1254382), page 21: GET ...
  giving up after 5 attempt(s)` or `FAILED catalog page 22: <error>`.
  Newlines in an error are flattened to spaces.
- `NEXT_PAGE=<n>`, the page the next run should start from.

The daily workflow ([.github/workflows/new-sld-pr.yml](.github/workflows/new-sld-pr.yml))
tees stdout to a file, takes the last `NEXT_PAGE=` value as the next
`SLD_LAST_PAGE`, and turns the `FAILED` lines into a list in the job
summary and, when it opens one, in the upstream PR body.

`NEXT_PAGE` is the **last page that returned products**, not the first
empty page past it: new products land at the end of the catalog
(Scalefast sorts by `release_date`), so that page is re-scraped next run
to pick up anything added to it since. The products on it that upstream
already has are not scraped again (§4.3), and the workflow opens a PR only
for the files that are new to the upstream checkout (git untracked-file
detection). If a product or catalog page
failed on an earlier page, `NEXT_PAGE` is that page instead, so the next
run retries it. A product whose decklist name is already taken (§6.2) is
listed as `FAILED` too but never moves `NEXT_PAGE` back, since it would
fail the same way on every run (`failForGood`). A run that got no products
at all prints the page it started from.

The exit code (§7) is `0` whenever at least one decklist was written or
already there (§4.3), even if other products failed — the run is still useful, and its failures are
listed for someone to look at. It is also `0` when every product found was
on the skip list: a page of nothing but bundles is not a broken run. It is
`1` only when nothing was written because something went wrong (a product
or catalog page failed), or when the catalog had no products at all from
the start page on (a wrong `SLD_LAST_PAGE`). A `1` stops the workflow
before it opens a PR or moves `SLD_LAST_PAGE`.

A scheduled run whose sync job fails or is cancelled, for that reason or
any other, posts the run link and its `FAILED` lines to Discord through the
`DISCORD_WEBHOOK_URL` repository secret, once per run for as long as it
keeps failing. The first successful run on `master`, scheduled or manual,
after such a post says that the sync recovered; it looks back at the `sync`
job of earlier `master` runs, so a failure elsewhere in a run, or a failed
manual run, never triggers it. A failed manual run posts nothing, and a run that succeeds with some products failed lists them
in the PR body only.

### 4.3 Products already upstream (`knownProducts`)

Before crawling, `knownProducts` reads every `.txt` file in the working
directory, which the daily workflow points at `data/sld/sld` in the
upstream checkout, and collects the product ID from each
`// SOURCE: https://secretlair.wizards.com/<path>/product/<id>` line
(§6.1); `/us/` and `/us/en/` links name the same product. A product whose
`ProductID` is among them is not scraped or written, and counts as
`known` in the run's report and its `Wrote N decklists, N already there`
log line.

The ID is used instead of the file name because upstream renames
decklists after merging them (e.g. `怪異学校 — Strange School.txt` became
`Strange School.txt`), and the SOURCE line survives a rename. Matching by
file name would write a renamed decklist again under its old name and
propose it upstream as new. A decklist whose SOURCE is not a Wizards product
page (an mtg.wiki or Reddit link) protects no product, so its product is
still scraped, and kept out of the PR only if its file name is unchanged.

---

## 5. Product-page scraping and matching (`scrapeProduct`)

Applies identically whether reached via catalog-crawl mode or explicit-URL
mode. `scrapeProduct` runs each step below through its own function:
`fetchProductPage` (§5.1), `parseCardList` (§5.2), `matchEdition` (§5.3),
`sortCardsByNumber` (§5.4), `ocrNumbers` (§5.5, with `galleryFoldMode`) and
`backfillNumbers` (§5.6). `matchEdition`, `ocrNumbers` and
`backfillNumbers` take the Scryfall search as a parameter (`searchFunc`),
and so does `scrapeProduct` itself: a run passes `search` (§9.3), and
tests pass canned results.

### 5.1 Fetch and title extraction

1. `GET` the product URL via `httpGet` (§3); a status outside 2xx fails
   the product with that status.
2. Parse the HTML with `goquery`.
3. Extract the title from `h1[class="product-title"]` (`productTitleSelector`).
   A page without one fails the product with `"no product title found"`:
   its markup has changed.
4. Run it through `cleanTitle` (§8) to get `(cardSet.Filename, cardSet.Title)`.

### 5.2 Card-line extraction

1. Every `li` inside `div[class="force-overflow"] ul` (`cardListSelector`)
   is treated as one card line and passed to `processLine` (§8.6), which in
   turn calls `cleanLine` (§8.2) on the raw text.
2. If that produces zero cards, `scrapeProduct` returns the error
   `"no cards found"` and the product is skipped entirely (no file written).

### 5.3 Edition matching against Scryfall

`matchTitle` is derived from `cardSet.Title` by stripping the literal suffixes
`" Foil Edition"`, `" Raised"`, and `" Galaxy"` — this stripped form is
used *only* for matching against Scryfall edition titles, never for output.

For each `(Title, URI)` header scraped from `scryfall.com/sets/sld` (§9.1),
in scrape/DOM order:

1. **Match test**: lowercase both `matchTitle` and `header.Title` and
   strip their accents (`foldTitle`: Wizards titles a drop "Véronique
   Meignaud" where Scryfall has "Veronique Meignaud"); match if `fuzzy.Match(a, b)` (subsequence fuzzy match, from
   `lithammer/fuzzysearch`) **or** either string contains the other as a
   substring. The **first** header satisfying this wins — there is no
   scoring or "best match" selection among multiple headers that could
   match.
2. On a match, re-run the exact query embedded in that header's URI
   (`?q=...`) against the Scryfall REST API via `searchURI` → `search`
   (§9.3). If this returns zero results, log and move on to the **next**
   header candidate (this header is not treated as authoritative, the
   loop continues) — matching does *not* stop at the first *title* match,
   only at the first title match that also yields usable Scryfall results.
   If Scryfall rejects the query as malformed (`bad_request`), log it and
   move on the same way, keeping the error for §5.7. Any other error
   (§9.3) makes `scrapeProduct` return it, and the product fails: no file
   is written.
3. **If the result count doesn't equal the scraped card count**
   (`len(results) != len(cards)`): the scraped `cards` list is **discarded
   and replaced wholesale** by `results`, via `inheritFinish`. Every
   replacement card is given `Count = 1`. Its `Foil`/`Etched` are inherited
   from the *scraped* card with the same name under `normalizeCardName`
   (§8.5.1), if one exists — this preserves per-card finish for a
   mixed-finish product page. Only when no scraped card matches a given
   replacement card at all does it fall back to copying `Foil`/`Etched`
   from `cards[0]` (the first originally-scraped card), as a best-effort
   default for a card this pass otherwise has no finish information for.
4. **Otherwise** (`len(results) == len(cards)`): `matchCardNumbers` (§8.5)
   aligns the two lists by name — exact match first, then a
   punctuation/case-insensitive fallback that also adopts Scryfall's
   spelling of the name, then, if exactly one card and one result are left
   over, pairs those two by elimination (see §8.5 for the three rounds).
5. Once a header produces usable results (step 2 succeeded), the loop
   **stops** (`match.matched = true`) — no further headers are tried even
   if a later one might have matched more cards.

If **no** header produces usable results, one more header is tried
(`closeEdition`): the only one whose title is at most one letter away from
`matchTitle`'s. Both titles are first reduced to lowercase letters and
digits without accents (`editionKey`), so punctuation never counts ("Thalia:
Beyond the Helvault" and "Thalia - Beyond the Helvault" are equal). The
title's numbers must also be identical, since a volume, year or class
number names a different edition however close the rest is: "Class of '88"
never takes "Class of '87". If the headers that qualify reduce to two or
more different titles, none is tried; one edition listed under several
headers is tried under each in page order, as in the loop above.
This recovers a typo on either side that the subsequence test cannot
bridge, such as Scryfall's "Teenage Mutant Ninja Turtles: The Might
Mutanimals" for Wizards' "Mighty". The header found is searched and applied
exactly as in steps 2–4, and is logged as `Trying Scryfall's "<title>", a
letter away from "<matchTitle>"` for each header tried. Because it only runs when nothing else
matched, it never changes the edition a product matched before.

If that also produces nothing, `match.matched` stays `false` and
`scrapeProduct` runs the OCR pass (§5.5) for this product, regardless of
the `-ocr` flag's value.

### 5.4 Sort

Immediately after the matching phase (**before** OCR and backfill run),
`cards` is sorted by `sortCardsByNumber`, using `sort.SliceStable` on:
1. `collectorNumberValue(number)` ascending (parses the leading run of
   ASCII digits in the number string as an integer; a card with no number
   yet, or a non-numeric-leading number, sorts as `0` — i.e. first);
2. tiebreak: lexical string comparison of the raw number field.

The sort is deliberately **stable**, not merely `sort.Slice`: in the common
case where OCR is about to run (§5.3 found no match), every card's `Number`
is still `""` at this point, so every pairwise comparison in the sort is
"equal" under this ordering. The OCR loop immediately after (§5.5) assumes
`cards[i]` lines up positionally with the `i`-th image in the product's
gallery (in original page/DOM order); stability is what guarantees that a
run of "equal" (all-unnumbered) cards keeps that original scrape order
through the sort, rather than an unstable sort being free to reorder them
and silently desync the OCR loop's image-to-card mapping.

### 5.5 OCR fallback

Runs when `doOCR` is true (either the `-ocr` flag, or forced because no
edition match was found, §5.3).

1. **Fold-mode detection** (`galleryFoldMode`): read
   `h2[class="pdp_title"]`'s text (`galleryTitleSelector`). If it contains
   `" ("`, parse the last whitespace-separated token, strip a leading `(` and trailing `)`, parse
   it as an integer (`expectedNumber`). If `expectedNumber == 2 * len(cards)`
   exactly, set `foldMode = true` — this handles product galleries that
   show two images per card (front and back) rather than one, so the
   physical image index needs to be halved to reach the corresponding
   logical card index. A gallery counting `2 * len(cards) + 1` is not a
   fold: an image beyond one per card is a product shot. Of 283 recent
   galleries, 30 have more images than cards without folding, while each
   of the 4 that fold counts exactly twice its cards.
2. Iterate every `.cards_carousel figure a` element
   (`galleryImageSelector`): the card image gallery's links, one per
   image, in card order. Every `figure a` on the page would also match
   the product slider above it, which repeats its YouTube video links
   three times (desktop, thumbnails, mobile) ahead of the card images; on
   26 of 283 recent product pages that put up to 21 video links first, and
   a page with no card gallery offers only videos. For each (index
   `i`, stops entirely — not just skips — if `i >= len(cards)` after
   fold-mode halving, logging `"Found more images than loaded cards..."`):
   - If `cards[i]` already has a `Number`, skip (return `true`, continue).
   - If the image has no `href`, skip.
   - Resolve a relative `href` (starting with `/`) against
     `https://secretlair.wizards.com`.
   - Download the image and run Tesseract OCR on it via
     `getNumberFromLink` → `extractNumber` (§10) to get a candidate number
     string. On any error (download, gosseract failure, or no number in
     the OCR text), log and skip this image without a Scryfall search,
     leaving the card unnumbered for now.
   - **Validate** the candidate: issue a live Scryfall search for
     `"<card name> cn:<candidate>"`. If it returns zero results, log
     `validation failed: no <name> numbered "<candidate>"` and **do not**
     assign the number — this card stays unnumbered and is eligible for
     the backfill pass (§5.6). If Scryfall rejects the query as
     malformed (`bad_request`), log `"validation failed: <error>"`, keep
     the error against this card (§5.7) and move on the same way. Any
     other error (§9.3) stops the loop and `scrapeProduct` returns it: the
     product fails rather than being written with the card unnumbered.
   - If valid: adopt the canonical Scryfall spelling of the name
     (`canonicalName`, §8.5) and assign the number.

### 5.6 Backfill

Runs **unconditionally** at the end of `scrapeProduct` (regardless of
whether OCR ran), if any card is still missing a `Number` after §5.3–§5.5:

1. Among cards that **do** have a number, find the one whose number
   **string is longest** (by character count, not by numeric value — see
   the note below) and record its numeric value (`cn`, the value of its
   leading digits, `collectorNumberValue`, so that a double-faced card's
   `2912a` anchors as 2912) and its position `pos` in the (already-sorted,
   §5.4) `cards` slice.
2. If no card has any number at all, log `"...worth a shot"` and stop —
   there is nothing to anchor a guess to.
3. If the anchor's numeric value `cn <= 0` (it has no leading digits),
   stop silently.
4. Otherwise, for every still-unnumbered card at index `j`: guess
   `num = cn + (j - pos)` — i.e., assume collector numbers are laid out as
   a simple contiguous integer sequence matching the (sorted) card order,
   anchored at the known card. Validate the guess with a live Scryfall
   search (`"<name> cn:<guess>"`) exactly as in §5.5; on success, adopt the
   canonical name and the guessed number; on zero results, log and leave
   that card permanently unnumbered for this run; on `bad_request`, log
   it, keep it against this card (§5.7) and leave the card unnumbered; on
   any other error (§9.3), `scrapeProduct` returns it and the product
   fails.

**Note on "longest, not largest"**: the anchor-selection heuristic compares
string *length*, not the parsed numeric value. Given the domain constraint
that SLD collector numbers are always 3+ digits (§10.3), this rarely
diverges from "numerically largest" in practice, but the two are not the
same rule — a hypothetical shorter number that happens to be numerically
larger than a padded/longer one would lose to the longer string here.

### 5.7 Rejected queries

A `bad_request` is an error, not "no such card", but it does not fail
the product on the spot: it is deterministic (retrying the same query
tomorrow gets the same answer), and the card it was resolving may still
get its number another way. So `scrapeProduct` keeps each one, by card,
in `rejected`:
- a rejected edition search (§5.3), when no header matched at all,
  counts against **every** card, since that search would have numbered
  them all; once any header matches, it is dropped;
- a rejected OCR validation (§5.5) or backfill validation (§5.6) counts
  against that card, replacing any edition-search error kept for it.

After the backfill, `rejectedQueryErr(cards, rejected)` returns the error
kept for the first card that is still unnumbered, and `scrapeProduct`
returns it: the product fails instead of being written with that card as
a bare `[SLD]` line. If every card the rejections touched was numbered
another way, the product is written as usual; the rejections only show in
the log. An unnumbered card with no rejection kept against it is written
unnumbered (§6.1).

---

## 6. Output

### 6.1 File format (`formatCards`)

```
// NAME: <cardSet.Title>
// SOURCE: <link>
// DATE: <releaseDate>          (this line omitted entirely if releaseDate == "")
<count> [SLD<:number>] <name>[ [foil]][ [etched]][ [token]]
...one line per card, in cardSet.Cards order (i.e. post-sort, §5.4)...
```

- `<:number>` is literally the string `:` + the collector number if
  `card.Number != ""`, or nothing at all (producing the literal text
  `[SLD]` with no colon) if the number was never resolved.
- The three optional suffix tags are emitted **in this fixed order**
  (`[foil]`, then `[etched]`, then `[token]`), each independently, so a
  card can carry more than one (e.g. `... [foil] [etched]`).
- Trailing newline after every card line; no blank line at end of file
  beyond that.

### 6.2 Destination

- **Explicit-URL mode** (`filename == ""` is passed to `dumpCards`): the
  full decklist text above is written to **stdout**. No file is created.
- **Catalog-crawl mode**: `dumpCards` is called with `cardSet.Filename`
  (derived in §8.4/cleanTitle) as the filename; the tool creates
  `<filename>.txt` **in the current working directory**, and never
  overwrites one already there —
  there is no `-o`/`--output-dir` flag. The daily workflow relies on this
  by setting `working-directory:` to the target path inside the cloned
  upstream repository before invoking the tool. After a successful file write, `log.Printf("Created '%s' (%s)", ...)`
  is emitted to **stderr** (not part of the stdout contract described in
  §4.2). If writing or closing the file fails, the partial file is removed
  and the error returned, so a truncated decklist is never left behind for
  the workflow to commit.
- A file of that name already there, from upstream or written earlier in
  the same crawl, fails the product with `errDecklistExists` ("a decklist
  with that name is already there") and leaves the file untouched. It is
  either the same product listed again under another ID (a relisting, or
  an older decklist with no `SOURCE` line, which `knownProducts` cannot
  match), or a different product whose name collides, which needs a look.
  Either way it shows up as a `FAILED` line instead of the workflow's
  `git checkout -f` quietly discarding the overwrite.

---

## 7. Exit codes

| Path | Exit code |
|---|---|
| `-version` | `0` |
| Scryfall header load fails (`loadScryfallHeaders` errors) | `1` |
| Scryfall card-name catalog fails to load (`loadCardNames` errors) | `1` |
| Explicit-URL mode, **all** URLs scraped/dumped successfully | `0` |
| Explicit-URL mode, **any** URL failed (all URLs are still attempted) | `1` |
| Catalog-crawl mode, `-page` not given (stays at default `-1`) | `1` |
| Catalog-crawl mode, the existing decklists cannot be read (`knownProducts` errors, §4.3) | `1` |
| Catalog-crawl mode, at least one decklist written or already there (§4.3; failures listed as `FAILED` lines, §4.2) | `0` |
| Catalog-crawl mode, no decklist written but nothing failed either, because every product found was on the skip list | `0` |
| Catalog-crawl mode, no decklist written or already there and something failed (every product that was not skipped failed, or the first catalog fetch failed) | `1` |
| Catalog-crawl mode, no products at all from the start page on (start page past the end of the catalog) | `1` |
| Either mode, interrupted by SIGINT or SIGTERM (§4) | `1` |

---

## 8. Name and title cleaning

### 8.1 `normalizeSpaces(s string) string`

Maps every rune for which `unicode.IsSpace` is true to a plain ASCII space
(`' '`). Applied as the **first** transformation in both `cleanLine` and
`cleanTitle`, before any `strings.Replace`/`strings.NewReplacer` call. This
ordering matters: `strings.NewReplacer` performs a single left-to-right
pass and never re-scans text it has already emitted, so a whitespace
variant that survived past the replacer (e.g. a non-breaking space inside
a phrase like `"Secret Lair x "`) can permanently prevent a
literal-string match (`"Secret Lair x "`) from firing, even if a
replacement pair for that exact whitespace character is *also* present in
the replacer — because the two pairs are needed to fire in a single pass
in the right order, on text the replacer hasn't already rewritten out from
under itself. Normalizing to plain spaces up front sidesteps the ordering
problem entirely.

### 8.2 `cleanLine(cardLine string, names *cardNames) (name string, count int, tags detectedTags, err error)`

Applied to one scraped bullet/line of card-list text. `detectedTags` is a
small struct (`Foil`, `Etched`, `Token bool`) recording which finish/type
tags were actually consumed as real variant markers during the steps
below — as opposed to a tag word that is part of the card's own name and
was therefore left alone. `processLine` (§8.6) uses this report directly,
rather than re-deriving Foil/Etched/Token from the raw line independently.

`names` is Scryfall's card-name catalog (§9.5). Every cut in steps 7–13
skips any match that falls inside a real card name the remainder contains
(`names.matches`), so e.g. "Phyrexian Altar", "Isshin, Two Heavens as One"
and "Etched Champion" survive intact while the same words elsewhere in the
line are still cut. A nil `names` protects nothing. Steps, in order:

1. `normalizeSpaces`.
2. Replace curly quotes: `’`→`'`, `”`→`"`, `“`→`"`.
3. `TrimSpace`.
4. `strings.SplitN(cardLine, "x ", 2)` — must yield exactly 2 fields
   (a count prefix and the rest of the line) or the function returns the
   error `"unexpected line format"`. Splitting on the **first**
   occurrence of `"x "` (not naive `Split`) means a card name that itself
   contains `"x "` (e.g. "Nyx Lotus") does not break this step.
5. Parse the first field as an integer count (`strconv.Atoi`); a
   non-numeric prefix returns the error `"invalid number in line"`.
6. `TrimSpace` the remainder — this is the working `cardLine` for the rest
   of the function.
7. Truncate at the first `(` outside a real name (drops parenthetical
   annotations like `(Retro Frame)`, but keeps "B.F.M. (Big Furry
   Monster)"). Then, if the remainder is exactly a real card name or the
   front face of one, return its front face (step 14) with no tags — this is
   what keeps the card literally named "Foil", and a full DFC name, from
   going through the cuts below.
8. **Foil-prefix stripping**: if the remainder has a `"Foil"` outside a
   real name and does not end with `"Foil Edition"` or `"Foil Etched"`,
   keep the text between the first such `"Foil"` and the next one (or the
   end of the line). This strips leading
   variant descriptors (e.g. `"Galaxy Foil Sol Ring"` → `"Sol Ring"`, and
   `"Foil Lavinia, Foil to Conspiracy"` → `"Lavinia, Foil to Conspiracy"`)
   and sets `tags.Foil`. If what is left is exactly a real card name,
   return it with `tags.Foil` set.
9. **Phyrexian-tag removal**: remove every `"Phyrexian"` outside a real
   name (the Phyrexian-language marker, e.g. "Phyrexian Vorinclex, Voice of
   Hunger" → "Vorinclex, Voice of Hunger"; "Showcase Phyrexian Tower" keeps
   its "Phyrexian").
10. **Tag-word stripping**: for each tag in `nameTags` (§8.3), remove every
    word-boundary match (original or lowercased form, via the precompiled
    `nameTagRegexps`) outside a real name. Whenever a tag actually removes
    something, the corresponding `detectedTags` field is set: `"Foil"` →
    `tags.Foil`, `"Etched"` → `tags.Etched`, `"Foil-etched"` → both,
    `"Token"`/`"Tokens"` → `tags.Token`. A tag word inside a real name is
    never removed and so never sets its flag: "Foil Etched Champion"
    reports `tags.Foil` (from step 8) but not `tags.Etched`.
11. **Flavor-name removal**: truncate at the first `" as "` outside a real
    name (strips "X as Y" flavor-name framing, but keeps "Fight as One").
12. **"Bob Ross Drop" special case**: truncate at the first `" with art"`
    outside a real name.
13. **DFC (double-faced card) standardization**: if the remainder has no
    `" // "`, surround every `"//"` outside a real name with spaces (so
    "SP//dr, Piloted by Peni" is left alone); then, if there is still no
    `" // "`, replace every `" / "` with `" // "`.
14. **Single-face reduction**: split on `" // "` and keep only the first
    face's name (this tool tracks front faces only).
15. Rename `"Sticker Sheets"` → `"Sticker sheet"` (matches upstream's
    naming for that product type).
16. Fixed typo corrections (exact substring replacements, unconditional):
    `Xenegos`→`Xenagos`, `Death Render`→`Deathrender`,
    `All is Dust`→`All Is Dust`, `Mistep`→`Misstep`,
    `Triumph of Hordes`→`Triumph of the Hordes`.
17. `TrimSpace` and return `(name, count, tags, nil)`.

### 8.3 `nameTags` and word-boundary matching

```go
var nameTags = []string{
    "Full-Text", "Full-Art", "Full-art", "Alt-Art",
    "Reversible", "Old Frame", "Retro Frame",
    "Poster", "Stained Glass",
    "Foil-etched", "Etched", "Foil", "Tokens", "Token",
    "Different", "Hand-Drawn", "Borderless",
    "Showcase", "Left-Handed", "Edition", "cards", "Japanese",
    "Regular Human Guy", "Ichor-E", "DFC", "Italian-language", "*",
    "REVERSIBLE",
}
```

Each tag is compiled once (`nameTagRegexps`, package-level `init`-time
closure) into a regex that:
- matches the tag verbatim **and** its lowercased form, when those differ
  (a tag that is already all-lowercase, e.g. `"cards"`, matches only that
  exact casing — no separate all-caps variant is synthesized for it);
- is anchored with `\b` on whichever end(s) touch a "word character"
  (letters, digits, `_`) — so `"Edition"` cannot match inside
  "Expedition", but a symbol-only tag like `"*"` (no word-character edges)
  is matched anywhere it appears, unchanged from naive substring removal.

Real card names that contain a tag word ("Etched Champion" and the seven
other "Etched ___" cards, "Lavinia, Foil to Conspiracy", "Finally!
Left-Handed Magic Cards") are protected by the card-name catalog (§9.5),
not by a fixed list, so a tag added to `nameTags` is automatically kept
out of every real card name, current and future.

### 8.4 `cleanTitle(title string) (filename string, name string)`

Applied to the product page's `<h1>` title. Produces two related but
distinct strings: `filename` (used as the on-disk basename, colons
replaced with hyphens) and `name` (used for display and as the `// NAME:`
line in the output file, colons preserved). Steps, in order:

1. `normalizeSpaces`.
2. **Pipe handling**: if the title contains `|`, replace the first
   occurrence of `" |"` with `":"`. If the *original* (pre-replacement)
   title additionally contains `"Extra Life"`, instead take only the
   segment before the first `" | "` from the original title, and if the
   original ended with `"Foil Edition"`, re-append `" Foil Edition"` to
   that segment. (This handles titles like
   `"Secret Lair x Extra Life | Avatar Foil Edition"`, keeping "Avatar" out
   of the fundraiser-campaign framing while preserving the finish suffix.)
3. Strip pricing: split on `" $"`, keep the first segment.
4. Apply the package-level `replacer` (a `strings.NewReplacer` over the
   pairs in `replacerStrings`, §8.4.1) in a single pass, then remove the
   words `Regular`, `DD`, `English` and `EN` on word boundaries only
   (`titleWordRegexp`), so that they never cut into a longer word such as
   "ODD" or "ENDLESS", and collapse every run of spaces either step left
   behind into one, trimming both ends.
5. Unless the title (post-replacer) contains `"High"`, strip the first
   occurrence of the literal prefix `"Secret Lair "` (note the trailing
   space, and the absence of "x " here — the `"Secret Lair x "` case was
   already handled by the replacer in step 4; this step catches the
   non-"x" phrasing, e.g. `"Secret Lair Bloomburrow"`). The `"High"`
   exception preserves the literal product line "Secret Lair High" as a
   name.
6. Replace `"S.P.E.C.I.A.L."` with `"SPECIAL"` (a Fallout tie-in title has
   too many periods to search for comfortably).
7. If the title now ends with exactly `"Foil"`, append `" Edition"`.
8. `name := TrimSpace(title)` — this is the second return value, and
   becomes `cardSet.Title`.
9. `filename := TrimSpace(strings.ReplaceAll(title, ":", "-"))` — this is
   the first return value.

#### 8.4.1 `replacerStrings` (applied as one `strings.NewReplacer` pass)

```
’ → '            ‘ → '            ® → (removed)      ™ → (removed)
﻿ → (removed)                ​ → (removed)
< → (removed)     > → (removed)   / → (removed)       \ → (removed)
* → (removed)     " - " → " "
" Is in " → " is in "             " is In " → " is in "
"Secret Lair x " → (removed)      "(English)" → (removed)
```

### 8.5 `matchCardNumbers(cards, results []CardData)` and canonical names

Three-round, in-place alignment used when the scraped card count exactly
matches the Scryfall edition's card count (§5.3 step 4):

- **Round 1 — exact match**: for each scraped card (in order), find the
  first result with a non-empty `Number` whose `Name` is byte-for-byte
  identical; assign its number and clear the result's `Number` so it can't
  be claimed twice.
- **Round 2 — normalized match**: for each scraped card still without a
  number, find the first *remaining* result whose name matches after
  `normalizeCardName` (§8.5.1) on both sides; assign its number **and**
  overwrite the scraped card's `Name` with the result's (Scryfall's)
  spelling, logging the substitution. This is what recovers from upstream
  typos or spurious punctuation in the scraped title (e.g. the product
  page listing `"Dosan, the Falling Leaf"` for the card actually named
  "Dosan the Falling Leaf") without needing a hardcoded fix per misspelling.
- **Round 3 — elimination**: if exactly one scraped card is still without
  a number **and** exactly one result still has one, pair them: assign the
  number and overwrite the scraped card's `Name` with the result's, even
  when the two differ by more than case or punctuation, logging
  `"By elimination, adopting Scryfall spelling ..."`. This recovers from a
  letter-level typo on the product page that Round 2 cannot bridge (e.g.
  `"Kutzil, Malament Exemplar"` listed for the card actually named
  "Kutzil, Malamet Exemplar"). It is safe because both lists start out the
  same length (the only caller guarantees it) and every match removes one
  entry from each side, so a single leftover on one side has no candidate
  but the single leftover on the other. With two or more left over on each
  side nothing is paired, since any pairing would be a guess, and those
  cards fall through to OCR (only with `-ocr`, since an edition matched)
  and backfill (§5.5–§5.6).

Running exact matches first (rather than only the normalized pass) exists
specifically so that two similarly-named cards in the same product can't
steal each other's slot via the looser comparison.

`canonicalName(results, name)` performs the equivalent single-name lookup
used by the OCR (§5.5) and backfill (§5.6) validation paths: given a
Scryfall search result set (typically one card, from a `name cn:number`
query) and a scraped name, if the result's name differs from the scraped
one but is equal under `normalizeCardName`, adopt the result's spelling.

#### 8.5.1 `normalizeCardName(name string) string`

Maps every rune to its lowercase form if it is a letter or digit
(`unicode.IsLetter`/`unicode.IsDigit`), and drops every other rune
entirely (punctuation, spaces, symbols). Two names compare equal under
this function if and only if they agree on their letters and digits,
ignoring case, spacing, and punctuation entirely.

### 8.6 `processLine(cards []CardData, line string, names *cardNames) ([]CardData, error)`

Wraps `cleanLine` with duplicate-merging and the "Different" expansion.
On a `cleanLine` error, the input `cards` slice is returned unchanged
alongside the error (safe to call in a loop over many lines, one bad line
does not lose prior progress).

- `card.Foil`, `card.Etched`, `card.Token` are set directly from the
  `detectedTags` `cleanLine` returns (§8.2) — not from an independent
  check of the raw line. This is what keeps a card whose real name happens
  to contain "Foil" or "Etched" (e.g. "Lavinia, Foil to Conspiracy", the
  "Etched ___" cards) from being misclassified as having that finish,
  since `cleanLine`'s protection of real card names (§8.2, §9.5), already
  needed for the name-cleaning itself, is the single source of truth for
  whether an occurrence of one of these words was a real variant marker.
- If the raw line contains `"Different"`, the count is expanded: `num`
  identical entries are appended, each with `Count = 1` (used for lines
  like "3x Different Full-Art Lands", representing N distinct/random
  prints tracked as N separate output lines rather than one line with
  Count=3). This branch **always appends** — it does not consult or merge
  with any existing entry, even across repeated calls with the same name.
- Otherwise, the existing `cards` slice is scanned for an entry with the
  same `Name`, `Foil`, `Etched` and `Token` as the new card; if
  found, its `Count` is incremented by `num` instead of a new entry being
  appended.

---

## 9. Scryfall integration detail

### 9.1 `loadScryfallHeaders(ctx) ([]scryfallHeader, error)`

`GET https://scryfall.com/sets/sld` (via `httpGet`, §3), parsed with
`goquery` by `parseEditionHeaders`. For every
element matching `.card-grid-header-content`: take its text, split on `•`
and keep the first segment (drops the trailing card-count annotation
Scryfall renders next to each edition name), trim whitespace → `Title`;
take the `href` of the first `a` descendant → `URI` (a prebuilt Scryfall
search URL with a `q=` query parameter already encoded for that edition).
Order of the returned slice matches DOM order on the page (Scryfall lists
Secret Lair editions in some site-defined order — not alphabetical, not
guaranteed stable across Scryfall site changes).

A page that yields no editions at all is an error, so the run exits `1`
(§7) instead of sending every product to OCR: it means the page's markup
changed.

### 9.2 `getScryfallClient()` and rate limiting

A single `*scryfall.Client` is constructed exactly once per process
(`sync.Once`), configured with:
- `WithUserAgent("sldownloader/1.0")`
- `WithLimiter(newScryfallLimiter())` — `ratelimit.New(2,
  ratelimit.WithoutSlack)`: one request every 500ms, Scryfall's hard limit
  for `/cards/search` ([rate limits](https://scryfall.com/docs/api/rate-limits)).
  Every `search`/`searchURI` call (§9.3, §9.4) is a `/cards/search`; the
  only other API call, the card-name catalog (§9.5), is one request per
  run, under the 10 requests/second Scryfall allows elsewhere.

`WithoutSlack` matters as much as the rate. `ratelimit.New` defaults to a
slack of 10: time spent not searching (OCR, Wizards page fetches) is
banked, and up to 10 requests then go out back to back. Scryfall answers a
burst like that with `rate_limited` and locks the client out for 30–60
seconds (its docs say 30, the error text says 60).
`TestScryfallLimiterNoBurst` checks that requests stay 500ms apart right
after a long idle. Every search therefore costs at least half a second of
run time.

**This sharing is load-bearing.** `go-scryfall`'s rate limiter is a field
on the `*scryfall.Client` struct; a limiter only paces requests made
through the *same* client instance. Constructing a new client per call
would defeat the limiter entirely — each fresh limiter starts unthrottled, so a tight loop of searches (the
OCR-validation and backfill-validation loops, §5.5/§5.6, each issue one
search per card) can burst well past 2 req/s and trigger Scryfall's
`rate_limited` error, which per Scryfall's own error text risks an IP-level
network block if ignored. How `search` handles one is in §9.3.

### 9.3 `search(ctx, query) ([]CardData, error)`

A query already answered in this run is answered again from memory
(`searchCache`), without a request: a Foil Edition and its nonfoil twin
send the same edition and validation searches. The answer kept includes
"no such card"; an error is never kept, so the next try asks Scryfall
again. Every caller gets its own copy, since `matchCardNumbers` and
`inheritFinish` modify the results they are given.

Otherwise it calls `Client.SearchCards` with `Unique: UniqueModePrints`,
`Order: OrderSet`, `Dir: DirAsc` (ascending by collector number),
`IncludeExtras: true`. For each returned card:
- **Excluded**: cards whose `PromoTypes` includes `"sldbonus"` (Secret
  Lair bonus cards — tracked by a separate mechanism upstream, not this
  tool's concern).
- **Excluded**: cards whose `CollectorNumber` ends in `★` (the star
  suffix Scryfall uses for older, now-duplicated foil-only printings).
- **Name**: only the first face is kept (`strings.Split(card.Name, " // ")[0]`),
  matching the single-face convention used throughout (§8.2 step 14).
- **Number**: `card.CollectorNumber`, with a literal `"a"` suffix appended
  if the card has more than one `CardFace` (Scryfall's own convention for
  distinguishing DFC/split-card printings that share a collector number
  base).
- **Token**: set when `TypeLine` contains `"Token"`. It reaches the output
  (`[token]`, §6.1) only when Scryfall's list replaces the scraped one
  (§5.3 step 3), since `inheritFinish` keeps it; aligned cards (§5.3
  step 4) take only Scryfall's name and number.

**Errors.** A query that matches no card is not an error: Scryfall
answers it with HTTP 404 and the error code `not_found`, and `search`
returns no cards and a nil error — the "no such card" that §5.3, §5.5
and §5.6 each handle. Every other failure is returned as an error,
wrapped with the query (`scryfall search "<query>": <code>: <details>`).
Reading one as "no such card" would leave cards unnumbered (`[SLD]` with
no collector number, §6.1) in a file the daily workflow commits upstream,
so `scrapeProduct` fails the product on it instead (in a crawl, a
`FAILED` line, §4.2), with one exception (`bad_request`, below). The
errors are:
- `rate_limited` (HTTP 429). Scryfall refuses every request for a while
  after one; its error text says to try again after 60 seconds, and an
  observed lockout lasted about that long, though requests kept arriving
  throughout it. `search` logs `"Rate limited by Scryfall, retrying in
  1m5s"`, waits `scryfallRateLimitWait` (65 s, or until the context
  ends, whose error it then returns) and retries the query once. A
  second `rate_limited` is returned as the error.
- `bad_request`, a malformed query (unclosed parentheses, or no term
  Scryfall understands). It is deterministic, so `scrapeProduct` fails
  the product only if the card the query was resolving gets no number
  some other way (§5.7).
- Any other API error code, a response that is not a Scryfall error
  object (an HTML outage page from a proxy), or a network error.

The classification is `isScryfallError(err, code)`, which matches
`go-scryfall`'s `*scryfall.Error` by its `Code` field (through any
wrapping), never by the error text. `search` gets the shared client
(§9.2) and hands off to `searchWithClient(ctx, client, query)`, which the
tests drive against a local server.

**Every page is read**: Scryfall answers 175 cards a page, and
`searchWithClient` asks for page 1, 2, … (`SearchCardsOptions.Page`) for
as long as a page says `has_more`, each request paced by the shared
limiter and waiting out one `rate_limited` answer like the first
(`searchPage`). Every query this tool sends today is one edition, or one
card by name and number, so each is still a single request.

### 9.4 `searchURI(ctx, search, uri) ([]CardData, error)`

Parses the `uri` (one of the prebuilt search URIs from §9.1), extracts its
`q` query parameter, and calls the given `search` (§9.3, or a test's
canned results) with that exact query string —
i.e., this re-executes precisely the search Scryfall's own site would run
for that edition's "view all prints" link, guaranteeing the same
inclusion/exclusion semantics.

### 9.5 `loadCardNames(ctx) (*cardNames, error)`

Once per run, after the headers (§9.1), `run()` fetches Scryfall's
`catalog/card-names` (every non-token English card name, about 35,000)
through the shared rate-limited client (§9.2) and builds a `cardNames`
from it. An error, or an empty catalog, makes the run exit `1` (§7):
without it `cleanLine` would cut into real card names.

`cardNames` holds:
- `names`: every full name, plus the front face of every `" // "` name, for
  the exact-name checks in §8.2 steps 7–8;
- `containing`: for each cut `cleanLine` makes (each `nameTagRegexps`
  entry, and `(`, `Foil`, `Phyrexian`, `" as "`, `" with art"`, `//`), the
  names that cut matches, except a name it matches entirely (the card
  "Foil", which only the exact-name check protects).

`names.matches(text, re)` returns the positions of `re` in `text`, minus
any that lie within an occurrence in `text` of one of `containing[re]`.
Building the index from the full catalog takes about 0.3s. Token names are
not in the catalog, so they get no protection.

---

## 10. OCR (`getNumberFromLink`, `extractNumber`)

### 10.1 `getNumberFromLink(ctx, client, link) (string, error)`

`ocrNumbers` (§5.5) builds one Tesseract client per product with
`newOCRClient` and passes it to every image: Tesseract loads its engine
and language data on the first image only. The client's whitelist,
`"0123456789 ™ ©"`, constrains recognition to digits, space, and the two
terminator glyphs described below. A client is not safe for concurrent
use. For each image:

1. Download the image bytes (`getImageBytes`, via `httpGet`, §3).
2. `SetImageFromBytes(data)` — errors surfaced.
3. `client.Text()` — run OCR, get the recognized text.
4. Split on whitespace into `fields`, then call `extractNumber` twice in
   sequence (§10.2): once with `minLen = 3`, and — only if that returns an
   empty string — again with `minLen = 2`.
5. If both passes come back empty, return the error `no collector number
   found`, never an empty number: the caller would otherwise validate it
   as `"<card name> cn:"`, a search Scryfall always answers `not_found`.

### 10.2 `extractNumber(fields []string, minLen int) string`

Scans `fields` in order. For each field:
- If it is exactly `"™"` or `"©"`, **return `""` immediately** — these are
  treated as hard terminators, on the assumption that OCR noise past the
  card's copyright/trademark line is not the collector number. This means
  a genuine number appearing *after* a stray `™`/`©` misread earlier in
  the OCR'd text is unreachable and the whole scan yields nothing, on
  **both** the `minLen=3` and `minLen=2` passes independently (each call
  re-scans `fields` from the start).
- Otherwise, if `len(field) > minLen` and the field parses cleanly as an
  integer (`strconv.Atoi`), return it — the **first** qualifying field
  wins.
- If nothing qualifies, return `""`.

### 10.3 The 3-digit floor is a deliberate domain constraint

The two-pass call in `getNumberFromLink` (`minLen=3` first, i.e. requiring
**4+** characters to match on the first pass; falling back to `minLen=2`,
i.e. **3+** characters, only if the first pass finds nothing anywhere in
the field list) means the OCR path will never return a 1- or 2-digit
collector number. **This is intentional and must not be "fixed" to accept
shorter numbers**: collector numbers in the `SLD` set are always 3 or more
digits. This has been raised in review and explicitly rejected by the
maintainer for exactly this reason — see AGENTS.md §4.2. Widening this
floor would not be a bug fix; it would break a correct assumption about
this specific set's numbering.

---

## 11. Dependencies

| Module | Purpose |
|---|---|
| `github.com/BlueMonday/go-scryfall` | Scryfall REST API client (card search) |
| `github.com/PuerkitoBio/goquery` | HTML parsing/querying (jQuery-style selectors) for both Wizards and Scryfall HTML scraping |
| `github.com/hashicorp/go-retryablehttp` | HTTP client with built-in retry/backoff behind `httpGet`: the Wizards product pages and gallery images, the Scalefast catalog API, and the scryfall.com set page |
| `github.com/lithammer/fuzzysearch` | Subsequence fuzzy string matching, used to match a cleaned product title against Scryfall edition titles |
| `github.com/otiai10/gosseract/v2` | cgo bindings to Tesseract OCR |
| `go.uber.org/ratelimit` | Leaky-bucket rate limiter, used to cap the shared Scryfall client at 2 req/s with no burst slack |
| `golang.org/x/text` | Unicode normalization, used to strip accents from titles before edition matching (`foldTitle`) |

Transitive: `benbjohnson/clock` (ratelimit's clock), `andybalholm/cascadia`
(goquery's CSS selector engine), `google/go-querystring`,
`hashicorp/go-cleanhttp` (retryablehttp's transport), `golang.org/x/net`.

Dependabot (`.github/dependabot.yml`) opens one grouped PR a week for Go
module updates and one for GitHub Actions updates.

`go.mod` sets `go 1.26.0`, the oldest Go that can build the module, and
`toolchain go1.26.11`, the release CI builds with: `setup-go`
(`go-version-file: go.mod`) installs the `toolchain` release when there is
one. Locally, a newer installed Go builds the module as it is; an older
one downloads go1.26.11 (`GOTOOLCHAIN=auto`). A dependency update that
needs a newer Go raises the `go` line.

---

## 12. Known limitations

- OCR never returns a 1- or 2-digit collector number (§10.3), by design:
  SLD numbers are always 3+ digits.
- A redesign of the Wizards product pages or the scryfall.com set page
  breaks the CSS selectors (§5.1, §5.2, §5.5, §9.1); it shows up as `no
  product title found` or `no cards found` failures across many products,
  or as the run failing with `no Secret Lair editions found`.

Improvements not yet made, if any, are listed in [todo/](todo/README.md).
