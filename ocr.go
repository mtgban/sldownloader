package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/otiai10/gosseract/v2"
)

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

// Whether the gallery shows every card twice, front and back, which its
// title reveals by counting exactly twice as many images as there are cards;
// one image more is a product shot, as in many galleries, not a fold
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
	return expectedNumber == 2*cardCount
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
