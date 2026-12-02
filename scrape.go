package main

import (
	"context"
	"errors"
	"log"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

// What the scraper reads off a secretlair.wizards.com product page; a
// redesign of the site breaks these first
const (
	// The product's name, which becomes the decklist's title and filename
	productTitleSelector = `h1[class="product-title"]`
	// One card line per bullet point, eg "1x Sol Ring"
	cardListSelector = `div[class="force-overflow"] ul li`
	// The gallery heading, ending in the image count, eg "Gallery (10)"
	galleryTitleSelector = `h2[class="pdp_title"]`
	// Links to the full-size card images, in card order, in the card image
	// gallery only: the product slider above it, repeated for desktop,
	// thumbnails and mobile, links to its YouTube videos with figures too
	galleryImageSelector = `.cards_carousel figure a`
)

// The Scryfall card search, which tests replace with canned results
type searchFunc func(ctx context.Context, query string) ([]CardData, error)

func scrapeProduct(ctx context.Context, search searchFunc, headers []scryfallHeader, names *cardNames, link string, doOCR bool) (*CardSet, error) {
	doc, err := fetchProductPage(ctx, link)
	if err != nil {
		return nil, err
	}
	var cardSet CardSet

	title := doc.Find(productTitleSelector).Text()
	if strings.TrimSpace(title) == "" {
		return nil, errors.New("no product title found")
	}
	cardSet.Filename, cardSet.Title = cleanTitle(title)

	log.Println(cardSet.Title)

	cards := parseCardList(doc, names)
	if len(cards) == 0 {
		return nil, errors.New("no cards found")
	}

	match, err := matchEdition(ctx, search, headers, cardSet.Title, cards)
	if err != nil {
		return nil, err
	}
	cards = match.cards
	if !match.matched {
		doOCR = true
	}

	sortCardsByNumber(cards)

	cardSet.Cards = cards

	// Queries Scryfall rejected as malformed, by card; a rejected edition
	// search counts against every card, since it would have numbered them all
	rejected := make([]error, len(cards))
	if !match.matched {
		for i := range rejected {
			rejected[i] = match.rejected
		}
	}

	if doOCR {
		if err := ocrNumbers(ctx, search, doc, cards, rejected); err != nil {
			return nil, err
		}
	}

	if err := backfillNumbers(ctx, search, cards, rejected); err != nil {
		return nil, err
	}

	if err := rejectedQueryErr(cards, rejected); err != nil {
		return nil, err
	}
	return &cardSet, nil
}

func fetchProductPage(ctx context.Context, link string) (*goquery.Document, error) {
	resp, err := httpGet(ctx, link)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	return goquery.NewDocumentFromReader(resp.Body)
}

// Read the card list off a product page's bullet points
func parseCardList(doc *goquery.Document, names *cardNames) []CardData {
	var cards []CardData
	var err error
	doc.Find(cardListSelector).Each(func(_ int, s *goquery.Selection) {
		line := s.Text()
		cards, err = processLine(cards, line, names)
		if err != nil {
			log.Printf("%s - %s", line, err.Error())
		}
	})
	return cards
}

// A query Scryfall rejected as malformed fails the product only when the
// card it was resolving got no number some other way
func rejectedQueryErr(cards []CardData, rejected []error) error {
	for i, card := range cards {
		if card.Number == "" && rejected[i] != nil {
			return rejected[i]
		}
	}
	return nil
}
