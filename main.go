// Command sldownloader turns Secret Lair product pages into decklists in the
// format of magic-preconstructed-decks, numbering each card through Scryfall.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/PuerkitoBio/goquery"
	"github.com/hashicorp/go-retryablehttp"
	"github.com/lithammer/fuzzysearch/fuzzy"
	"github.com/otiai10/gosseract/v2"
	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

// Wizards can answer 503 with a Retry-After of an hour, which the default
// backoff waits out in full before every retry; never wait past RetryWaitMax
func cappedBackoff(minWait, maxWait time.Duration, attempt int, resp *http.Response) time.Duration {
	return min(retryablehttp.DefaultBackoff(minWait, maxWait, attempt, resp), maxWait)
}

// Use one browser User-Agent for every httpGet request, avoiding host-specific
// overrides. Scalefast requires it; the Scryfall API identifies the app separately.
const userAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// The longest any single attempt waits for its response; retries follow
const requestTimeout = 60 * time.Second

func newRetryClient() *retryablehttp.Client {
	client := retryablehttp.NewClient()
	client.Backoff = cappedBackoff
	client.HTTPClient.Timeout = requestTimeout
	return client
}

// One client for every page, image and catalog fetch, so connections are
// reused across a run; it logs each request and retry to stderr
var httpClient = newRetryClient()

// GET link, failing on any status outside 2xx so that an error page is never
// parsed as content; the caller closes the body
func httpGet(ctx context.Context, link string) (*http.Response, error) {
	req, err := retryablehttp.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", link, resp.Status)
	}
	return resp, nil
}

func getImageBytes(ctx context.Context, link string) ([]byte, error) {
	resp, err := httpGet(ctx, link)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	return io.ReadAll(resp.Body)
}

func extractNumber(fields []string, minLen int) string {
	for _, field := range fields {
		// Finding any of these characters means it's over
		switch field {
		case "™", "©":
			return ""
		}
		if len(field) > minLen {
			_, err := strconv.Atoi(field)
			if err == nil {
				return field
			}
		}
	}
	return ""
}

// A Tesseract client for reading collector numbers, to reuse for every
// image of a product: its engine and language data load on the first image
// only. The caller closes it
func newOCRClient() (*gosseract.Client, error) {
	client := gosseract.NewClient()

	// We only want to find numbers and special terminator characters
	if err := client.SetWhitelist("0123456789 ™ ©"); err != nil {
		client.Close()
		return nil, err
	}
	return client, nil
}

func getNumberFromLink(ctx context.Context, client *gosseract.Client, link string) (string, error) {
	data, err := getImageBytes(ctx, link)
	if err != nil {
		return "", err
	}

	err = client.SetImageFromBytes(data)
	if err != nil {
		return "", err
	}

	text, err := client.Text()
	if err != nil {
		return "", err
	}

	fields := strings.Fields(text)
	num := extractNumber(fields, 3)
	if num == "" {
		num = extractNumber(fields, 2)
	}
	if num == "" {
		return "", errors.New("no collector number found")
	}

	return num, nil
}

type CardSet struct {
	Title    string
	Filename string
	Cards    []CardData
}

type CardData struct {
	Name   string
	Number string
	Foil   bool
	Etched bool
	Token  bool
	Count  int
}

// Which finish/type tags cleanLine actually stripped as real variant
// markers, as opposed to a tag word that is part of the card's own name
// (see cardNames)
type detectedTags struct {
	Foil   bool
	Etched bool
	Token  bool
}

// Random prefixes to remove from card names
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

// Match tags on word boundaries only, so that eg "Edition" does not eat into
// "Expedition", covering both the original and the lowercase form of each tag
var nameTagRegexps = func() []*regexp.Regexp {
	isWordChar := func(c byte) bool {
		return c == '_' || ('0' <= c && c <= '9') ||
			('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
	}
	regexps := make([]*regexp.Regexp, 0, len(nameTags))
	for _, tag := range nameTags {
		pattern := regexp.QuoteMeta(tag)
		if lower := strings.ToLower(tag); lower != tag {
			pattern = "(?:" + pattern + "|" + regexp.QuoteMeta(lower) + ")"
		}
		if isWordChar(tag[0]) {
			pattern = `\b` + pattern
		}
		if isWordChar(tag[len(tag)-1]) {
			pattern += `\b`
		}
		regexps = append(regexps, regexp.MustCompile(pattern))
	}
	return regexps
}()

// The cuts cleanLine makes besides nameTags
var (
	parenRegexp     = regexp.MustCompile(`\(`)
	foilRegexp      = regexp.MustCompile(`Foil`)
	phyrexianRegexp = regexp.MustCompile(`Phyrexian`)
	flavorRegexp    = regexp.MustCompile(` as `)
	withArtRegexp   = regexp.MustCompile(` with art`)
	slashesRegexp   = regexp.MustCompile(`//`)
)

// Every real card name, from Scryfall, so that cleanLine can tell a variant
// marker or flavor name apart from the same text inside a card's own name
type cardNames struct {
	names map[string]bool
	// For each cut, the names it would break
	containing map[*regexp.Regexp][]string
}

func newCardNames(list []string) *cardNames {
	cuts := append(slices.Clone(nameTagRegexps),
		parenRegexp, foilRegexp, phyrexianRegexp, flavorRegexp, withArtRegexp, slashesRegexp)

	n := &cardNames{
		names:      make(map[string]bool, len(list)),
		containing: make(map[*regexp.Regexp][]string),
	}
	for _, name := range list {
		n.names[name] = true
		// Product pages may list only the front face
		if front, _, found := strings.Cut(name, " // "); found {
			n.names[front] = true
		}
		for _, re := range cuts {
			// A name made only of the cut, like the card Foil, protects nothing
			if match := re.FindString(name); match != "" && match != name {
				n.containing[re] = append(n.containing[re], name)
			}
		}
	}
	return n
}

// Report whether text is exactly a real card name, or the front face of one
func (n *cardNames) is(text string) bool {
	return n != nil && n.names[strings.TrimSpace(text)]
}

// Return the [start, end) of every match of re in text, except those inside
// a real card name that text contains
func (n *cardNames) matches(text string, re *regexp.Regexp) [][]int {
	all := re.FindAllStringIndex(text, -1)
	if n == nil || len(all) == 0 {
		return all
	}
	var free [][]int
	for _, m := range all {
		if !n.protected(text, re, m) {
			free = append(free, m)
		}
	}
	return free
}

func (n *cardNames) protected(text string, re *regexp.Regexp, m []int) bool {
	for _, name := range n.containing[re] {
		for i := 0; i < len(text); {
			j := strings.Index(text[i:], name)
			if j < 0 {
				break
			}
			start := i + j
			if start <= m[0] && m[1] <= start+len(name) {
				return true
			}
			i = start + 1
		}
	}
	return false
}

// Replace the given [start, end) spans of text
func replaceMatches(text string, matches [][]int, replacement string) string {
	var b strings.Builder
	last := 0
	for _, m := range matches {
		b.WriteString(text[last:m[0]])
		b.WriteString(replacement)
		last = m[1]
	}
	b.WriteString(text[last:])
	return b.String()
}

func frontFace(name string) string {
	return strings.TrimSpace(strings.Split(name, " // ")[0])
}

// Turn any unicode white space into a plain one, in its own pass: the
// replacers below are single-pass and never rescan their own output, so eg
// "Secret Lair x " could never match a title where a non-breaking space had
// just been replaced
func normalizeSpaces(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, s)
}

// Derive the card name, removing any special tag, and report which
// finish/type tags were actually found along the way. No cut removes text
// inside a real card name the line contains, eg "Phyrexian Altar" or
// "Isshin, Two Heavens as One"; names may be nil, which protects nothing
func cleanLine(cardLine string, names *cardNames) (string, int, detectedTags, error) {
	var tags detectedTags

	// Unicode characters
	cardLine = normalizeSpaces(cardLine)
	cardLine = strings.ReplaceAll(cardLine, "’", "'")
	cardLine = strings.ReplaceAll(cardLine, "”", "\"")
	cardLine = strings.ReplaceAll(cardLine, "“", "\"")
	cardLine = strings.TrimSpace(cardLine)

	// Only split on the first separator, card names may contain "x " too
	fields := strings.SplitN(cardLine, "x ", 2)
	if len(fields) != 2 {
		return "", 0, tags, errors.New("unexpected line format")
	}

	num, err := strconv.Atoi(fields[0])
	if err != nil {
		return "", 0, tags, errors.New("invalid number in line")
	}
	cardLine = strings.TrimSpace(fields[1])

	// Remove anything appearing after a parenthesis
	if m := names.matches(cardLine, parenRegexp); len(m) > 0 {
		cardLine = cardLine[:m[0][0]]
	}
	if names.is(cardLine) {
		return frontFace(cardLine), num, tags, nil
	}

	// Remove everything before "Foil" to catch variants like Galaxy Textured etc,
	// as long as they are before the card name and not a tag after it
	if m := names.matches(cardLine, foilRegexp); len(m) > 0 &&
		!strings.HasSuffix(cardLine, "Foil Edition") && !strings.HasSuffix(cardLine, "Foil Etched") {
		end := len(cardLine)
		if len(m) > 1 {
			end = m[1][0]
		}
		cardLine = cardLine[m[0][1]:end]
		tags.Foil = true
		if names.is(cardLine) {
			return frontFace(cardLine), num, tags, nil
		}
	}

	// Remove the Phyrexian language tag
	cardLine = replaceMatches(cardLine, names.matches(cardLine, phyrexianRegexp), "")

	// Remove random prefixes from card names
	for i, tag := range nameTags {
		m := names.matches(cardLine, nameTagRegexps[i])
		if len(m) == 0 {
			continue
		}
		cardLine = replaceMatches(cardLine, m, "")
		switch tag {
		case "Foil":
			tags.Foil = true
		case "Etched":
			tags.Etched = true
		case "Foil-etched":
			tags.Foil = true
			tags.Etched = true
		case "Token", "Tokens":
			tags.Token = true
		}
	}

	// Remove flavor names
	if m := names.matches(cardLine, flavorRegexp); len(m) > 0 {
		cardLine = cardLine[:m[0][0]]
	}

	// Bob Ross Drop
	if m := names.matches(cardLine, withArtRegexp); len(m) > 0 {
		cardLine = cardLine[:m[0][0]]
	}

	// Standardize DFC
	if !strings.Contains(cardLine, " // ") {
		cardLine = replaceMatches(cardLine, names.matches(cardLine, slashesRegexp), " // ")
	}
	if strings.Contains(cardLine, " / ") && !strings.Contains(cardLine, " // ") {
		cardLine = strings.ReplaceAll(cardLine, " / ", " // ")
	}

	// Only keep one face of the card
	cardLine = strings.Split(cardLine, " // ")[0]

	// Use upstream sheet name
	cardLine = strings.ReplaceAll(cardLine, "Sticker Sheets", "Sticker sheet")

	// Typo
	cardLine = strings.ReplaceAll(cardLine, "Xenegos", "Xenagos")
	cardLine = strings.ReplaceAll(cardLine, "Death Render", "Deathrender")
	cardLine = strings.ReplaceAll(cardLine, "All is Dust", "All Is Dust")
	cardLine = strings.ReplaceAll(cardLine, "Mistep", "Misstep")
	cardLine = strings.ReplaceAll(cardLine, "Triumph of Hordes", "Triumph of the Hordes")

	return strings.TrimSpace(cardLine), num, tags, nil
}

var replacerStrings = []string{
	// Unicode characters
	"’", "'",
	"‘", "'",
	"®", "",
	"™", "",
	// Non-visible unicode white spaces
	"\uFEFF", "",
	"\u200B", "",
	// Windows special characters
	"<", "",
	">", "",
	"/", "",
	"\\", "",
	"*", "",
	" - ", " ",
	// Compatibility layer
	" Is in ", " is in ",
	" is In ", " is in ",
	"Secret Lair x ", "",
	"(English)", "",
}

var replacer = strings.NewReplacer(replacerStrings...)

// Words cut from titles, on word boundaries only, so that eg "DD" does not
// eat into "ODD" or "EN" into "ENDLESS"
var titleWordRegexp = regexp.MustCompile(`\b(?:Regular|DD|English|EN)\b`)

// Generate two strings representing the deck name
// The first output is a compatible, file-system safe string to be used as a filename
// The second output is the upstream name of the deck with as few modifications as possible
func cleanTitle(title string) (string, string) {
	title = normalizeSpaces(title)

	// Keep only the relevant portion of the name, ie we can strip "Extra Life"
	// but not Avatar, when the name is separated by a pipe
	if strings.Contains(title, "|") {
		ogTitle := title
		title = strings.Replace(title, " |", ":", 1)

		if strings.Contains(ogTitle, "Extra Life") {
			title = strings.Split(ogTitle, " | ")[0]
			if strings.HasSuffix(ogTitle, "Foil Edition") {
				title += " Foil Edition"
			}
		}
	}

	// Remove pricing from the title
	title = strings.Split(title, " $")[0]

	// Clean up!
	title = replacer.Replace(title)
	title = titleWordRegexp.ReplaceAllString(title, "")
	// Every cut above may leave a double space behind
	title = strings.Join(strings.Fields(title), " ")

	// "Secret Lair High" needs to stay
	if !strings.Contains(title, "High") {
		title = strings.Replace(title, "Secret Lair ", "", 1)
	}

	// Fallout has too many dots and makes searching for it harder
	title = strings.Replace(title, "S.P.E.C.I.A.L.", "SPECIAL", 1)

	// Foil
	if strings.HasSuffix(title, "Foil") {
		title += " Edition"
	}

	originalName := strings.TrimSpace(title)

	title = strings.ReplaceAll(title, ":", "-")
	filename := strings.TrimSpace(title)

	return filename, originalName
}

// In case of error, the input cards is returned as is, so this fuction can be
// reused in a loop multiple times
func processLine(cards []CardData, line string, names *cardNames) ([]CardData, error) {
	var card CardData

	if line == "" {
		return cards, nil
	}

	cardLine, num, tags, err := cleanLine(line, names)
	if err != nil {
		return cards, err
	}

	card.Foil = tags.Foil
	card.Etched = tags.Etched
	card.Token = tags.Token
	card.Name = cardLine
	card.Count = num

	if strings.Contains(line, "Different") {
		for i := 0; i < num; i++ {
			card.Count = 1
			cards = append(cards, card)
			log.Printf("1x %s", card.Name)
		}
	} else {
		// Check if the card was already inserted, if so increase count, else just add it
		idx := -1
		for i := range cards {
			if cards[i].Name == card.Name && cards[i].Foil == card.Foil && cards[i].Etched == card.Etched {
				idx = i
				break
			}
		}
		if idx != -1 {
			cards[idx].Count += num
			log.Printf("0x %s (increased previous count)", card.Name)
		} else {
			cards = append(cards, card)
			log.Printf("%dx %s", card.Count, card.Name)
		}
	}

	return cards, nil
}

// Sort cards by collector number, stably: every card is still unnumbered at
// this point when no edition match was found, so every comparison is equal,
// and the OCR pass right after this call assumes cards[i] still lines up
// with the i-th gallery image - an unstable sort is free to reorder equal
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

// What the scraper reads off a secretlair.wizards.com product page; a
// redesign of the site breaks these first
const (
	// The product's name, which becomes the decklist's title and filename
	productTitleSelector = `h1[class="product-title"]`
	// One card line per bullet point, eg "1x Sol Ring"
	cardListSelector = `div[class="force-overflow"] ul li`
	// The gallery heading, ending in the image count, eg "Gallery (10)"
	galleryTitleSelector = `h2[class="pdp_title"]`
	// Links to the full-size gallery images, in card order
	galleryImageSelector = `figure a`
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
		log.Println(matchTitle, "was not found, will try OCR")
	}
	return match, nil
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

// Whether the gallery shows every card twice, front and back, which its
// title reveals by counting twice as many images as there are cards
func galleryFoldMode(doc *goquery.Document, cardCount int) bool {
	galleryTitle := doc.Find(galleryTitleSelector).Text()
	if !strings.Contains(galleryTitle, " (") {
		return false
	}
	fields := strings.Fields(galleryTitle)
	expectedNum := fields[len(fields)-1]
	expectedNum = strings.TrimLeft(expectedNum, "(")
	expectedNum = strings.TrimRight(expectedNum, ")")
	expectedNumber, _ := strconv.Atoi(expectedNum)
	return expectedNumber/2 == cardCount
}

// Number the cards still missing one by OCR of the gallery images, which
// line up with the cards in page order, validating each number on Scryfall
func ocrNumbers(ctx context.Context, search searchFunc, doc *goquery.Document, cards []CardData, rejected []error) error {
	// Sometimes pages have twice as many images because they are front and back,
	// but we're interested in only the front to grab the number, so set a flag
	// that makes the later chunk skip duplicated images
	foldMode := galleryFoldMode(doc, len(cards))

	client, err := newOCRClient()
	if err != nil {
		return err
	}
	defer client.Close()

	// Find numbers by pulling images and OCR numbers out
	var searchErr error
	doc.Find(galleryImageSelector).EachWithBreak(func(i int, s *goquery.Selection) bool {
		if foldMode {
			i /= 2
		}
		if i >= len(cards) {
			log.Println("Found more images than loaded cards, something may be off")
			return false
		}

		if cards[i].Number != "" {
			return true
		}

		imgLink, found := s.Attr("href")
		if !found {
			return true
		}
		if strings.HasPrefix(imgLink, "/") {
			imgLink = "https://secretlair.wizards.com" + imgLink
		}

		num, err := getNumberFromLink(ctx, client, imgLink)
		if err != nil {
			log.Println(imgLink, err)
			return true
		}

		res, err := search(ctx, fmt.Sprintf("%s cn:%s", cards[i].Name, num))
		if isScryfallError(err, "bad_request") {
			log.Println("validation failed:", err)
			rejected[i] = err
			return true
		}
		if err != nil {
			searchErr = err
			return false
		}
		if len(res) == 0 {
			log.Printf("validation failed: no %s numbered %q", cards[i].Name, num)
			return true
		}

		cards[i].Name = canonicalName(res, cards[i].Name)
		cards[i].Number = num
		return true
	})
	return searchErr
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

	// Find the longest number among those founds and the position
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
		cards[j].Number = num
	}
	return nil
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

// Render a decklist in the upstream text format
func formatCards(cardSet *CardSet, link, releaseDate string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "// NAME: %s\n", cardSet.Title)
	fmt.Fprintf(&b, "// SOURCE: %s\n", link)
	if releaseDate != "" {
		fmt.Fprintf(&b, "// DATE: %s\n", releaseDate)
	}
	for _, card := range cardSet.Cards {
		number := ""
		if card.Number != "" {
			number = ":" + card.Number
		}
		fmt.Fprintf(&b, "%d [SLD%s] %s", card.Count, number, card.Name)
		if card.Foil {
			b.WriteString(" [foil]")
		}
		if card.Etched {
			b.WriteString(" [etched]")
		}
		if card.Token {
			b.WriteString(" [token]")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// A crawl never overwrites a decklist: one of the same name is either the
// same product listed again or a different one that needs a look
var errDecklistExists = errors.New("a decklist with that name is already there")

func dumpCards(cardSet *CardSet, link, releaseDate, filename string) error {
	text := formatCards(cardSet, link, releaseDate)
	if filename == "" {
		_, err := io.WriteString(os.Stdout, text)
		return err
	}

	filename += ".txt"
	file, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s: %w", filename, errDecklistExists)
	}
	if err != nil {
		return err
	}
	_, err = io.WriteString(file, text)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		// Never leave a truncated decklist behind for the sync to commit
		os.Remove(filename)
		return err
	}

	log.Printf("Created '%s' (%s)", filename, releaseDate)
	return nil
}

func run() int {
	pageOpt := flag.Int("page", -1, "Which page to start from (0 for the very beginning)")
	doOCROpt := flag.Bool("ocr", false, "Enable OCR to derive collector numbers")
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

	scrape := func(ctx context.Context, link string) (*CardSet, error) {
		return scrapeProduct(ctx, search, headers, names, link, *doOCROpt)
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
	// Products not scraped because a decklist already names them (knownProducts)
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
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".txt" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		for _, match := range sourceProductRegexp.FindAllSubmatch(data, -1) {
			known[string(match[1])] = true
		}
	}
	return known, nil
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

const (
	productURL     = "https://secretlair.wizards.com/us/product/"
	maxItemsInResp = 50
	scalefastURL   = "https://storesearch.eu.scalefast.com/StoreSearch?userID=10751401&locale=en_US&currency=USD&crit=ALL&sort=release_date&count=50&env=prod&offset="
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
}

func (p ScalefastProduct) title() string {
	if len(p.Descriptions) > 0 {
		return p.Descriptions[0].Title
	}
	return p.ProductID
}

func getProducts(ctx context.Context, offset int) (*ScalefastResponse, error) {
	resp, err := httpGet(ctx, scalefastURL+fmt.Sprint(offset))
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
