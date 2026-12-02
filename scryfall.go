package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BlueMonday/go-scryfall"
	"github.com/PuerkitoBio/goquery"
	"go.uber.org/ratelimit"
)

const scryfallURL = "https://scryfall.com/sets/sld"

// Each Secret Lair edition's heading on scryfall.com/sets/sld, holding its
// title and a link to the search for its cards
const editionHeaderSelector = ".card-grid-header-content"

// Scryfall allows 2 requests per second on /cards/search, which every search
// uses; the only other call is the card-name catalog, once per run
const scryfallReqPerSecond = 2

// A rate_limited error asks to try again after 60 seconds, and every request
// in that window is refused; wait a little longer so the retry lands after it
var scryfallRateLimitWait = 65 * time.Second

// The rate limiter lives on the client, so a single shared client is needed
// for it to actually pace requests across calls
var (
	scryfallClientOnce sync.Once
	scryfallClient     *scryfall.Client
	scryfallClientErr  error
)

func getScryfallClient() (*scryfall.Client, error) {
	scryfallClientOnce.Do(func() {
		scryfallClient, scryfallClientErr = scryfall.NewClient(
			scryfall.WithUserAgent("sldownloader/1.0"),
			scryfall.WithLimiter(newScryfallLimiter()),
		)
	})
	return scryfallClient, scryfallClientErr
}

// Without slack, so that idle time (OCR, Wizards page fetches) never banks
// a burst of back-to-back requests
func newScryfallLimiter(opts ...ratelimit.Option) ratelimit.Limiter {
	return ratelimit.New(scryfallReqPerSecond, append(opts, ratelimit.WithoutSlack)...)
}

type scryfallHeader struct {
	Title string
	URI   string
}

func loadScryfallHeaders(ctx context.Context) ([]scryfallHeader, error) {
	resp, err := httpGet(ctx, scryfallURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	doc, err := goquery.NewDocumentFromReader(resp.Body)
	if err != nil {
		return nil, err
	}

	headers := parseEditionHeaders(doc)
	if len(headers) == 0 {
		return nil, errors.New("no Secret Lair editions found on " + scryfallURL)
	}
	return headers, nil
}

// Read each edition's title and search link off the Secret Lair set page
func parseEditionHeaders(doc *goquery.Document) []scryfallHeader {
	var headers []scryfallHeader
	doc.Find(editionHeaderSelector).Each(func(i int, s *goquery.Selection) {
		title := s.Text()
		title = strings.Split(title, "•")[0]
		title = strings.TrimSpace(title)

		uri, _ := s.Find("a").Attr("href")
		headers = append(headers, scryfallHeader{
			Title: title,
			URI:   uri,
		})
	})
	return headers
}

// Load every real card name, which cleanLine must never cut into
func loadCardNames(ctx context.Context) (*cardNames, error) {
	client, err := getScryfallClient()
	if err != nil {
		return nil, err
	}
	catalog, err := client.GetCardNamesCatalog(ctx)
	if err != nil {
		return nil, err
	}
	if len(catalog.Data) == 0 {
		return nil, errors.New("empty card name catalog")
	}
	return newCardNames(catalog.Data), nil
}

// Make a search call rebuilding the query used in the headers
func searchURI(ctx context.Context, search searchFunc, uri string) ([]CardData, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, err
	}
	return search(ctx, u.Query().Get("q"))
}

// Whether err is a Scryfall API error with this code, such as not_found for
// a search that matches no card
func isScryfallError(err error, code string) bool {
	var scryfallErr *scryfall.Error
	return errors.As(err, &scryfallErr) && scryfallErr.Code == code
}

// Search results by query, kept for the whole run: a Foil Edition and its
// nonfoil twin repeat the same searches, and each costs half a second of
// Scryfall's search budget
type searchCache struct {
	mu      sync.Mutex
	results map[string][]CardData
}

var scryfallSearchCache = &searchCache{results: map[string][]CardData{}}

// Answer query from the cache, or from Scryfall and keep the answer, "no
// such card" included; an error is never kept. Callers may modify the cards
// they get back
func (c *searchCache) search(ctx context.Context, client *scryfall.Client, query string) ([]CardData, error) {
	c.mu.Lock()
	cards, found := c.results[query]
	c.mu.Unlock()
	if found {
		return slices.Clone(cards), nil
	}

	cards, err := searchWithClient(ctx, client, query)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.results[query] = slices.Clone(cards)
	c.mu.Unlock()
	return cards, nil
}

func search(ctx context.Context, query string) ([]CardData, error) {
	client, err := getScryfallClient()
	if err != nil {
		return nil, err
	}
	return scryfallSearchCache.search(ctx, client, query)
}

// One page of a search, waiting out a rate_limited answer once
func searchPage(ctx context.Context, client *scryfall.Client, query string, so scryfall.SearchCardsOptions) (scryfall.CardListResponse, error) {
	result, err := client.SearchCards(ctx, query, so)
	if isScryfallError(err, "rate_limited") {
		log.Printf("Rate limited by Scryfall, retrying in %s", scryfallRateLimitWait)
		select {
		case <-ctx.Done():
			return scryfall.CardListResponse{}, ctx.Err()
		case <-time.After(scryfallRateLimitWait):
		}
		result, err = client.SearchCards(ctx, query, so)
	}
	return result, err
}

// A query that matches no card returns no cards and no error. Anything else
// Scryfall refuses (rate limiting that outlasts one wait, a server or network
// error, a malformed query) is an error, never mistaken for no such card.
func searchWithClient(ctx context.Context, client *scryfall.Client, query string) ([]CardData, error) {
	so := scryfall.SearchCardsOptions{
		Unique:        scryfall.UniqueModePrints,
		Order:         scryfall.OrderSet,
		Dir:           scryfall.DirAsc, // Order by CNs
		IncludeExtras: true,
	}
	// Every page of results, not only the first 175 cards
	var cards []scryfall.Card
	for page := 1; ; page++ {
		so.Page = page
		result, err := searchPage(ctx, client, query, so)
		if isScryfallError(err, "not_found") {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("scryfall search %q: %w", query, err)
		}
		cards = append(cards, result.Cards...)
		if !result.HasMore {
			break
		}
	}

	var out []CardData
	for _, card := range cards {
		// Make sure to exclude bonus cards, they are tracked elsewhere
		if slices.Contains(card.PromoTypes, "sldbonus") {
			continue
		}
		// Skip (older) duplicated foil-only cards
		if strings.HasSuffix(card.CollectorNumber, "★") {
			continue
		}

		// Only preserve one chunk of the card
		name := strings.Split(card.Name, " // ")[0]

		number := card.CollectorNumber
		// Special case since upstream treates faces differently
		if len(card.CardFaces) > 0 {
			number += "a"
		}

		// In case we need it for later
		isToken := strings.Contains(card.TypeLine, "Token")

		out = append(out, CardData{
			Name:   name,
			Number: number,
			Token:  isToken,
		})
	}

	return out, nil
}
