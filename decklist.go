package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
)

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
