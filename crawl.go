package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Words that mark a bundle or a foreign-language product, matched on word
// boundaries so that eg "SP" never matches inside "SPONGEBOB"
var skipWordRegexp = regexp.MustCompile(`\b(?:Bundle|BUNDLE|Japanese|JP|SP)\b`)

// Commander Decks and the Dandân Deck, not "Star Trek: Lower Decks"
var skipDeckRegexp = regexp.MustCompile(`\bDeck\b`)

// Special releases, matched anywhere in a title
var skipPhrases = []string{
	"Festival in a Box",
	"Transformers TCG",
	"DRAGON’S ENDGAME",
	"They're Just Like Us but",
	"Heads I Win, Tails",
	"Deluxe Collection",
	"Heroes of the Borderlands",
	"Welcome to the Hellfire Club",
	"D&D Sapphire Anniversary",
	"Fan Merch",
	"30th Anniversary Edition",
	"Countdown Kit",
	"The Zeta Set",
	// An axe, withdrawn from sale and still in the catalog
	"Secret Lair Hatchet",
}

// Skip any bundle and special releases
func isSkipped(title string) bool {
	if skipWordRegexp.MatchString(title) {
		return true
	}
	if strings.Contains(title, "Secret Lair") && skipDeckRegexp.MatchString(title) {
		return true
	}
	return slices.ContainsFunc(skipPhrases, func(phrase string) bool {
		return strings.Contains(title, phrase)
	})
}

// The outcome of a catalog crawl, which the daily workflow reads off stdout
type crawlReport struct {
	// Products found in the catalog, including skipped ones
	products int
	// Decklists written
	written int
	// Products not scraped because a decklist already names them
	// (knownProducts), or scraped into the same cards as a decklist of the
	// same name, as a drop listed again under another ID is
	known int
	// Where the next crawl should start
	nextPage int
	// One line per product, or catalog page, that failed
	failures []string
	// The page of the first failure that a later crawl may get past, when
	// retry is set
	retryPage int
	retry     bool
}

// Record a failure on page, logging it too; the next crawl starts from the
// first such page to try again
func (r *crawlReport) fail(page int, failure string) {
	r.failForGood(page, failure)
	if !r.retry {
		r.retryPage, r.retry = page, true
	}
}

// Record a failure that would only repeat on another try, such as a
// decklist name already taken, so it never holds the next crawl back
func (r *crawlReport) failForGood(page int, failure string) {
	failure = strings.ReplaceAll(failure, "\n", " ")
	log.Println("page", page, "-", failure)
	r.failures = append(r.failures, failure)
}

// Whether the crawl produced nothing because something went wrong: every
// product failed, the catalog could not be fetched, or it had no products
// from the start page on. A partial failure is only listed for someone to
// look at, a page of nothing but skipped products is not a failure, and a
// product with a decklist already counts as one written
func (r *crawlReport) failed() bool {
	return r.written+r.known == 0 && (len(r.failures) > 0 || r.products == 0)
}

// Where the next crawl should start: the last page with products, where new
// products land, or the first page where something failed that a retry may
// get past; where this crawl started when no page had products (lastPage -1)
func (r *crawlReport) resumePage(startPage, lastPage int) int {
	page := startPage
	if lastPage >= 0 {
		page = lastPage
	}
	if r.retry && r.retryPage < page {
		page = r.retryPage
	}
	return page
}

// The product page of a decklist's SOURCE line, with the product ID in it
var sourceProductRegexp = regexp.MustCompile(`(?m)^// SOURCE: https://secretlair\.wizards\.com/\S*/product/(\d+)\s*$`)

// The IDs of the products whose decklists are in dir, read off their SOURCE
// lines: upstream renames decklists, so a file name does not identify one
func knownProducts(dir string) (map[string]bool, error) {
	return decklistMatches(dir, sourceProductRegexp)
}

// A card line's collector number, without leading zeros, eg "338" for
// "1 [SLD:0338] Sticker sheet"
var decklistNumberRegexp = regexp.MustCompile(`\[SLD:0*([0-9]+[a-z]*)\]`)

// The collector numbers the decklists in dir already give their cards,
// which lookupNumbers never hands to another product
func decklistNumbers(dir string) (map[string]bool, error) {
	return decklistMatches(dir, decklistNumberRegexp)
}

// The first submatch of every match of re across the decklists in dir
func decklistMatches(dir string, re *regexp.Regexp) (map[string]bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	found := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".txt" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		for _, match := range re.FindAllSubmatch(data, -1) {
			found[string(match[1])] = true
		}
	}
	return found, nil
}

// One page of the catalog, from offset on, which tests replace
type catalogFunc func(ctx context.Context, offset int) (*ScalefastResponse, error)

// A product page turned into a decklist, which tests replace
type scrapeFunc func(ctx context.Context, link string) (*CardSet, error)

// Crawl the catalog from startPage up to its last page, as the catalog's
// total counts them, or to the first empty page, writing out a decklist for
// every product not on the skip list and not already known
func crawl(ctx context.Context, catalog catalogFunc, scrape scrapeFunc, known map[string]bool, startPage int) crawlReport {
	var report crawlReport
	lastPage := -1

pages:
	for page := startPage; ; page++ {
		if err := ctx.Err(); err != nil {
			report.fail(page, "interrupted: "+err.Error())
			break
		}
		resp, err := catalog(ctx, page*maxItemsInResp)
		if err != nil {
			report.fail(page, fmt.Sprintf("catalog page %d: %v", page, err))
			break
		}
		if len(resp.Products) == 0 {
			break
		}
		lastPage = page

		for _, product := range resp.Products {
			if err := ctx.Err(); err != nil {
				report.fail(page, "interrupted: "+err.Error())
				break pages
			}
			report.products++
			releaseDate := product.ReleaseDate.Format("2006-01-02")

			shouldSkip := false
			for _, desc := range product.Descriptions {
				if isSkipped(desc.Title) {
					shouldSkip = true
					fmt.Printf("\"%s\",%s\n", desc.Title, releaseDate)
					break
				}
			}
			if !shouldSkip && (product.isMerch() || product.isDungeonsAndDragons()) {
				shouldSkip = true
				fmt.Printf("\"%s\",%s\n", product.title(), releaseDate)
			}
			if shouldSkip {
				continue
			}
			if known[product.ProductID] {
				report.known++
				continue
			}

			link := productURL + product.ProductID
			cardSet, err := scrape(ctx, link)
			if err == nil {
				err = dumpCards(cardSet, link, releaseDate, cardSet.Filename)
			}
			if errors.Is(err, errDecklistSame) {
				log.Printf("page %d - %s (%s): %v", page, product.title(), link, err)
				report.known++
				continue
			}
			if err != nil {
				failure := fmt.Sprintf("%s (%s), page %d: %v", product.title(), link, page, err)
				if errors.Is(err, errDecklistExists) {
					report.failForGood(page, failure)
				} else {
					report.fail(page, failure)
				}
				continue
			}
			report.written++
		}

		// Nothing past the catalog's total, should its pages never run dry
		if resp.Total > 0 && (page+1)*maxItemsInResp >= resp.Total {
			break
		}
	}

	report.nextPage = report.resumePage(startPage, lastPage)
	return report
}

const (
	productURL     = "https://secretlair.wizards.com/us/product/"
	maxItemsInResp = 50
	scalefastURL   = "https://storesearch.eu.scalefast.com/StoreSearch?userID=10751401&locale=en_US&currency=USD&crit=ALL&sort=release_date&env=prod"
)

type ScalefastResponse struct {
	Count    int                `json:"count"`
	Total    int                `json:"total"`
	Products []ScalefastProduct `json:"products"`
}

type ScalefastProduct struct {
	ProductID    string    `json:"productID"`
	ReleaseDate  time.Time `json:"release_date"`
	Descriptions []struct {
		Lang  string `json:"lang"`
		Title string `json:"title"`
	} `json:"descriptions"`
	// An object of custom fields, or an empty array when there are none
	CustomFields json.RawMessage `json:"custom_fields"`
	// The store sections it is listed in
	Categories []ScalefastCategory `json:"categories"`
}

// A store section, eg "bu-SL. Chaos Vault: Brain Dead" or "bu- D&D. Atlas"
type ScalefastCategory struct {
	CategoryName string `json:"categoryName"`
}

// The flags in the product's cf_kw_product_type custom field, eg FOIL,
// NON_FOIL, BUNDLE or CHAOS_VAULT; none when it has no custom fields
func (p ScalefastProduct) productTypes() []string {
	var fields struct {
		ProductType []string `json:"cf_kw_product_type"`
	}
	if json.Unmarshal(p.CustomFields, &fields) != nil {
		return nil
	}
	return fields.ProductType
}

// Whether the product is Chaos Vault goods rather than a drop of cards:
// every Chaos Vault drop of cards is flagged FOIL or NON_FOIL, while a hat,
// a deckbox or another game's booster box is flagged with neither
func (p ScalefastProduct) isMerch() bool {
	types := p.productTypes()
	return slices.Contains(types, "CHAOS_VAULT") &&
		!slices.Contains(types, "FOIL") && !slices.Contains(types, "NON_FOIL")
}

// Whether the product is a Dungeons & Dragons book or set, which the store
// lists in its own sections, named "bu- D&D. Atlas", "bu- D&D Nikola" and
// so on, rather than a drop of Magic cards
func (p ScalefastProduct) isDungeonsAndDragons() bool {
	return slices.ContainsFunc(p.Categories, func(c ScalefastCategory) bool {
		return strings.HasPrefix(c.CategoryName, "bu- D&D")
	})
}

func (p ScalefastProduct) title() string {
	if len(p.Descriptions) > 0 {
		return p.Descriptions[0].Title
	}
	return p.ProductID
}

// The catalog page from offset on, sized by maxItemsInResp so that the
// crawl's offsets always line up with the pages it gets
func catalogPageURL(offset int) string {
	return fmt.Sprintf("%s&count=%d&offset=%d", scalefastURL, maxItemsInResp, offset)
}

func getProducts(ctx context.Context, offset int) (*ScalefastResponse, error) {
	resp, err := httpGet(ctx, catalogPageURL(offset))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var response ScalefastResponse
	err = json.Unmarshal(data, &response)
	if err != nil {
		return nil, err
	}

	return &response, nil
}
