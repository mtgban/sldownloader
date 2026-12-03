// Command sldownloader turns Secret Lair product pages into decklists in the
// format of magic-preconstructed-decks, numbering each card through Scryfall.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
)

func run() int {
	pageOpt := flag.Int("page", -1, "Which page to start from (0 for the very beginning)")
	versionOpt := flag.Bool("version", false, "Print the version and exit")
	flag.Parse()

	version := "unknown"
	if info, ok := debug.ReadBuildInfo(); ok {
		version = formatVersion(info)
	}
	if *versionOpt {
		fmt.Println("sldownloader", version)
		return 0
	}
	log.Println("sldownloader", version)

	// Ctrl-C or a cancelled CI job stops the run at the next product; a
	// second signal kills it outright
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	headers, err := loadScryfallHeaders(ctx)
	if err != nil {
		log.Println("Unable to query scryfall:", err)
		return 1
	}
	log.Println("Parsed Scryfall set page,", len(headers), "products found")

	names, err := loadCardNames(ctx)
	if err != nil {
		log.Println("Unable to load the Scryfall card names:", err)
		return 1
	}
	log.Println("Loaded", len(names.names), "Scryfall card names and front faces")

	// Numbers the decklists here already use, never handed to another card
	taken, err := decklistNumbers(".")
	if err != nil {
		log.Println("Unable to read the existing decklists:", err)
		return 1
	}

	scrape := func(ctx context.Context, link string) (*CardSet, error) {
		return scrapeProduct(ctx, search, headers, names, taken, link)
	}

	if args := flag.Args(); len(args) > 0 {
		exitCode := 0
		for i, arg := range args {
			if ctx.Err() != nil {
				log.Println("Interrupted")
				return 1
			}
			cardSet, err := scrape(ctx, arg)
			if err != nil {
				log.Println("page", i, "-", err)
				exitCode = 1
				continue
			}

			err = dumpCards(cardSet, arg, "", "")
			if err != nil {
				log.Println(err)
				exitCode = 1
			}
		}
		return exitCode
	}

	if *pageOpt < 0 {
		log.Println("Missing starting -page argument")
		return 1
	}

	// Decklists are written to the working directory, next to those already there
	known, err := knownProducts(".")
	if err != nil {
		log.Println("Unable to read the existing decklists:", err)
		return 1
	}

	report := crawl(ctx, getProducts, scrape, known, *pageOpt)

	for _, failure := range report.failures {
		fmt.Println("FAILED", failure)
	}
	log.Printf("Wrote %d decklists, %d already there, %d failed, in the future you can start from page %d",
		report.written, report.known, len(report.failures), report.nextPage)
	fmt.Printf("NEXT_PAGE=%d\n", report.nextPage)

	if report.failed() || ctx.Err() != nil {
		return 1
	}
	return 0
}

// The module version this binary was built from, which Go derives from the
// commit (eg "v0.0.0-20261001113826-4d78459cd2c3+dirty"); when the version
// does not carry the commit, as in a "(devel)" build, the commit follows it
func formatVersion(info *debug.BuildInfo) string {
	version := info.Main.Version
	if version == "" {
		version = "(unknown)"
	}
	var revision, dirty string
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value[:min(12, len(setting.Value))]
		case "vcs.modified":
			if setting.Value == "true" {
				dirty = "+dirty"
			}
		}
	}
	if revision != "" && !strings.Contains(version, revision) {
		version += " " + revision + dirty
	}
	return version
}

func main() {
	os.Exit(run())
}
