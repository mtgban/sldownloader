package main

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/lithammer/fuzzysearch/fuzzy"
	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

// Sort cards by collector number, stably: every card is still unnumbered at
// this point when no edition match was found, so every comparison is equal,
// and backfillNumbers assumes the cards still run in page order, which is
// the order of their numbers - an unstable sort is free to reorder equal
// elements and would silently break that assumption
func sortCardsByNumber(cards []CardData) {
	sort.SliceStable(cards, func(i, j int) bool {
		a, b := collectorNumberValue(cards[i].Number), collectorNumberValue(cards[j].Number)
		if a != b {
			return a < b
		}
		return cards[i].Number < cards[j].Number
	})
}

// Compare collector numbers by their numeric value, so that eg 689 sorts
// before 1005, keeping any unnumbered card at the front
func collectorNumberValue(number string) int {
	i := 0
	for i < len(number) && number[i] >= '0' && number[i] <= '9' {
		i++
	}
	value, err := strconv.Atoi(number[:i])
	if err != nil {
		return 0
	}
	return value
}

// Compare card names ignoring case and punctuation, so that eg a spurious
// comma in "Dosan, the Falling Leaf" still matches the Scryfall name
func normalizeCardName(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, name)
}

// Retrieve the canonical Scryfall spelling of a name from the results, as
// long as it only differs in case or punctuation from the scraped one
func canonicalName(results []CardData, name string) string {
	for _, result := range results {
		if result.Name != name && normalizeCardName(result.Name) == normalizeCardName(name) {
			log.Printf("Adopting Scryfall spelling '%s' over '%s'", result.Name, name)
			return result.Name
		}
	}
	return name
}

// When Scryfall's edition search returns a different card count than what
// was scraped, the scraped list is replaced wholesale by the search
// results (see scrapeProduct) - but each replacement card still needs a
// Foil/Etched finish. Try to inherit it from the scraped card with the
// same name, so a mixed-finish product doesn't get every card's finish
// flattened to whatever the first scraped card happened to be; only fall
// back to that default when no scraped card matches at all.
func inheritFinish(scraped []CardData, results []CardData) []CardData {
	for i := range results {
		var foil, etched bool
		if len(scraped) > 0 {
			foil, etched = scraped[0].Foil, scraped[0].Etched
		}
		for _, orig := range scraped {
			if normalizeCardName(orig.Name) == normalizeCardName(results[i].Name) {
				foil, etched = orig.Foil, orig.Etched
				break
			}
		}
		results[i].Foil = foil
		results[i].Etched = etched
		results[i].Count = 1
	}
	return results
}

// Assign the collector numbers found on Scryfall to the scraped cards,
// preferring exact name matches so that similar names cannot steal each
// other's slot, then retrying while ignoring case and punctuation, in which
// case the Scryfall spelling of the name is adopted too. Finally, if the
// two rounds above leave exactly one card and exactly one result
// unmatched, pair them by elimination and adopt Scryfall's name outright,
// even though it may differ from the scraped one by more than punctuation
// - this is what recovers from a genuine source-page typo (eg "Kutzil,
// Malament Exemplar" scraped for the real "Kutzil, Malamet Exemplar"),
// which normalizeCardName alone cannot bridge. It is safe specifically
// because cards and results always start out the same length (the only
// caller only reaches this function when that holds): every match removes
// one entry from each side, so if exactly one remains on one side, exactly
// one remains on the other too, and there is no other candidate either
// one of them could be.
func matchCardNumbers(cards, results []CardData) {
	for i := range cards {
		for j := range results {
			if results[j].Number != "" && cards[i].Name == results[j].Name {
				cards[i].Number = results[j].Number

				// Reset so we can skip on reuse
				results[j].Number = ""
				break
			}
		}
	}

	for i := range cards {
		if cards[i].Number != "" {
			continue
		}
		for j := range results {
			if results[j].Number != "" && normalizeCardName(cards[i].Name) == normalizeCardName(results[j].Name) {
				log.Printf("Adopting Scryfall spelling '%s' over '%s'", results[j].Name, cards[i].Name)
				cards[i].Name = results[j].Name
				cards[i].Number = results[j].Number

				// Reset so we can skip on reuse
				results[j].Number = ""
				break
			}
		}
	}

	var unmatchedCards []int
	for i := range cards {
		if cards[i].Number == "" {
			unmatchedCards = append(unmatchedCards, i)
		}
	}
	var unmatchedResults []int
	for j := range results {
		if results[j].Number != "" {
			unmatchedResults = append(unmatchedResults, j)
		}
	}
	if len(unmatchedCards) == 1 && len(unmatchedResults) == 1 {
		i, j := unmatchedCards[0], unmatchedResults[0]
		log.Printf("By elimination, adopting Scryfall spelling '%s' over '%s'", results[j].Name, cards[i].Name)
		cards[i].Name = results[j].Name
		cards[i].Number = results[j].Number
	}
}

// The outcome of matching a product against Scryfall's Secret Lair editions
type editionMatch struct {
	cards []CardData
	// Whether an edition matched and numbered the cards
	matched bool
	// An edition search Scryfall rejected as malformed, if any
	rejected error
}

// Number the cards from the first Scryfall edition whose title matches the
// product's and whose search returns cards: aligned by name when the counts
// agree, replaced by Scryfall's list when they do not. When no title
// matches, the one edition a letter away is tried (closeEdition). A search
// Scryfall rejects as malformed moves on to the next edition; any other
// Scryfall error fails the product
func matchEdition(ctx context.Context, search searchFunc, headers []scryfallHeader, title string, cards []CardData) (editionMatch, error) {
	match := editionMatch{cards: cards}
	matchTitle := title
	matchTitle = strings.ReplaceAll(matchTitle, " Foil Edition", "")
	matchTitle = strings.ReplaceAll(matchTitle, " Raised", "")
	matchTitle = strings.ReplaceAll(matchTitle, " Galaxy", "")

	// Number the cards from header's search, reporting whether it had any
	try := func(header scryfallHeader) (bool, error) {
		results, err := searchURI(ctx, search, header.URI)
		if isScryfallError(err, "bad_request") {
			log.Println(err)
			match.rejected = err
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if len(results) == 0 {
			log.Println("empty result set from Scryfall, ignoring")
			return false, nil
		}

		log.Printf("Found these possible card numbers: %+v", results)
		if len(results) != len(match.cards) {
			log.Println("... but the contents differ, we trust Scryfall...")
			match.cards = inheritFinish(match.cards, results)
		} else {
			matchCardNumbers(match.cards, results)
		}
		match.matched = true
		return true, nil
	}

	a := foldTitle(matchTitle)
	for _, header := range headers {
		b := foldTitle(header.Title)
		if !fuzzy.Match(a, b) && !strings.Contains(a, b) && !strings.Contains(b, a) {
			continue
		}
		found, err := try(header)
		if err != nil {
			return match, err
		}
		if found {
			break
		}
	}
	if !match.matched {
		for _, header := range closeEdition(headers, matchTitle) {
			log.Printf("Trying Scryfall's %q, a letter away from %q", header.Title, matchTitle)
			found, err := try(header)
			if err != nil {
				return match, err
			}
			if found {
				break
			}
		}
	}
	if !match.matched {
		log.Println(matchTitle, "was not found, will look up each card")
	}
	return match, nil
}

// Number each card still missing one from its only Secret Lair printing on
// Scryfall, adopting Scryfall's name for it: an exact-name search also
// matches a printing's flavor name, as in "Xenk, Paladin Unbroken" for
// Rashel, Fist of Torm. A card printed in more
// than one drop stays unnumbered, and so does one whose only printing has a
// number a decklist already gives a card (taken): Scryfall may not list a
// new drop yet, and then a card's older printing is the only one it knows.
// A malformed query is kept in rejected, as for backfillNumbers
func lookupNumbers(ctx context.Context, search searchFunc, cards []CardData, rejected []error, taken map[string]bool) error {
	for i := range cards {
		// A double quote would end Scryfall's exact-name syntax early
		if cards[i].Number != "" || strings.Contains(cards[i].Name, `"`) {
			continue
		}
		res, err := search(ctx, fmt.Sprintf(`!"%s" set:sld`, cards[i].Name))
		if isScryfallError(err, "bad_request") {
			log.Println("lookup failed:", err)
			rejected[i] = err
			continue
		}
		if err != nil {
			return err
		}
		if len(res) != 1 {
			log.Printf("%s has %d Secret Lair printings, leaving it unnumbered", cards[i].Name, len(res))
			continue
		}
		if taken[strings.TrimLeft(res[0].Number, "0")] {
			log.Printf("%s: its only Secret Lair printing, %s, is already in a decklist", cards[i].Name, res[0].Number)
			continue
		}
		if res[0].Name != cards[i].Name {
			log.Printf("Adopting Scryfall name '%s' over '%s'", res[0].Name, cards[i].Name)
			cards[i].Name = res[0].Name
		}
		cards[i].Number = res[0].Number
	}
	return nil
}

// A title reduced to its lowercase letters and digits, without accents, so
// that "Thalia: Beyond the Helvault" and "Thalia - Beyond the Helvault" agree
func editionKey(title string) string {
	return normalizeCardName(foldTitle(title))
}

// The headers of the edition whose title is at most one letter away from
// title's, with the same numbers in both, when exactly one edition is: a
// typo on either side, as in Scryfall's "The Might Mutanimals", but never
// "Class of '87" for '88. An edition listed under several headers returns
// them all, in page order
func closeEdition(headers []scryfallHeader, title string) []scryfallHeader {
	numbers := func(key string) string {
		return strings.Join(strings.FieldsFunc(key, func(r rune) bool { return !unicode.IsDigit(r) }), " ")
	}
	key := editionKey(title)
	var found []scryfallHeader
	editions := map[string]bool{}
	for _, header := range headers {
		other := editionKey(header.Title)
		if numbers(other) == numbers(key) && fuzzy.LevenshteinDistance(key, other) <= 1 {
			found = append(found, header)
			editions[other] = true
		}
	}
	if len(editions) != 1 {
		return nil
	}
	return found
}

// Lowercase a title and strip its accents, since Wizards and Scryfall do
// not always spell a name the same way (eg "Véronique" and "Veronique")
func foldTitle(title string) string {
	folded, _, err := transform.String(transform.Chain(norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC), title)
	if err != nil {
		folded = title
	}
	return strings.ToLower(folded)
}

// Number the cards still missing one by assuming the collector numbers run
// on from the card with the longest number, in card order, validating each
// guess on Scryfall
func backfillNumbers(ctx context.Context, search searchFunc, cards []CardData, rejected []error) error {
	foundNum := 0
	for _, card := range cards {
		if card.Number != "" {
			foundNum++
		}
	}
	if foundNum == len(cards) {
		return nil
	}
	log.Println("Couldn't parse all images, trying to backfill...")

	// Find the longest number among those found and the position
	num := ""
	pos := -1
	for i, card := range cards {
		if card.Number != "" {
			if len(card.Number) > len(num) {
				num = card.Number
				pos = i
			}
		}
	}

	// If we found something derive the number for the others
	if num == "" {
		log.Println("...worth a shot")
		return nil
	}
	// Only the digits count, so that a double-faced card's "2912a" anchors
	// the guesses as 2912
	cn := collectorNumberValue(num)
	if cn <= 0 {
		return nil
	}
	for j := range cards {
		if cards[j].Number != "" {
			continue
		}
		num = fmt.Sprint(cn + j - pos)

		res, err := search(ctx, fmt.Sprintf("%s cn:%s", cards[j].Name, num))
		if isScryfallError(err, "bad_request") {
			log.Println("validation failed:", err)
			rejected[j] = err
			continue
		}
		if err != nil {
			return err
		}
		if len(res) == 0 {
			log.Printf("validation failed: no %s numbered %q", cards[j].Name, num)
			continue
		}
		cards[j].Name = canonicalName(res, cards[j].Name)
		// As Scryfall gives it, with the "a" a double-faced card carries
		cards[j].Number = res[0].Number
	}
	return nil
}
