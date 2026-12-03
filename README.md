# sldownloader
The only drop that matters is a downloaded one

`sldownloader` is a small Go tool that retrieves Secret Lair product pages and extracts the **card names** and their **collector numbers** via Scryfall and a few heuristics. It writes one decklist per product in the format of [magic-preconstructed-decks](https://github.com/taw/magic-preconstructed-decks/), ready to drop into taw's `data/sld/sld/` folder.

---

## Features

- Scrapes product pages, either from a paginated catalog API or explicit URLs.
- Parses card lists, cleaning the output of any extra characters.
- Matches each product to its Scryfall edition to number the cards, keeping Scryfall's spelling of each name.
- Without a matching edition, numbers each card from its only Secret Lair printing on Scryfall.
- Backfills missing numbers by inferring contiguous sequences when possible.
- Runs daily in GitHub Actions and opens a PR upstream with any new drops, listing products that failed; a failed run posts to Discord.

---

## Installation

It is plain Go, with no C libraries to install:

```bash
go install github.com/mtgban/sldownloader@latest
```

From a checkout, `make build` builds `./sldownloader`, and `make check` runs the tests and linters.

---

## Usage

You can run the tool by setting a starting page from which the catalog will be read (until there is no more data), with `-page 0` starting from the very beginning. It writes a `.txt` decklist per product into the current directory:

```bash
./sldownloader -page 1
```

or with explicit product page URLs, printing each decklist to stdout:

```bash
./sldownloader https://secretlair.wizards.com/eu/en/product/1002048/showcase-bloomburrow
```

`./sldownloader -version` prints the version and commit the binary was built from.

---

## License

MIT
