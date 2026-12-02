package main

import (
	"errors"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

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

// In case of error, the input cards is returned as is, so this function can be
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
		// Check if the card was already inserted, if so increase count, else
		// just add it; a different finish, or a token of the same name, is
		// a different printing
		idx := -1
		for i := range cards {
			if cards[i].Name == card.Name && cards[i].Foil == card.Foil && cards[i].Etched == card.Etched &&
				cards[i].Token == card.Token {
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
