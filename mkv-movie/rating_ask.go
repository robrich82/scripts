package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// askRating asks for an NZ rating code. header opens the prompt; def is what a
// blank answer gives (RatingNone: none) and blankDoes says so. The choice is
// echoed back, so a slip shows before it is cached. An interrupted ask gives
// RatingNone, not def.
func askRating(ask func(string) (string, error), header string, def NZRating, blankDoes string) NZRating {
	question := "Enter rating (" + validRatings + ")"
	if def != RatingNone {
		question += " [" + string(def) + "]"
	}
	msg := header + "\n" + question + ", or blank to " + blankDoes + ": "
	for {
		ans, err := ask(msg)
		if errors.Is(err, context.Canceled) {
			return RatingNone
		}
		ans = strings.TrimSpace(ans)
		rating, ok := def, true
		if ans != "" {
			rating, ok = ParseNZRating(ans)
		}
		if ok {
			if rating != RatingNone {
				fmt.Printf("  → %s\n", rating)
			}
			return rating
		}
		msg = fmt.Sprintf("  %q is not a valid rating. Enter (%s) or blank to %s: ", ans, validRatings, blankDoes)
	}
}
