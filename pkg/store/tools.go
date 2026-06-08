package store

import (
	"encoding/json"
	"slices"
)

func walkChain(startID string, fetch func(string) (*chainStoreEntry, error)) ([]json.RawMessage, error) {
	history := make([]json.RawMessage, 0)
	first := true
	for curr := startID; curr != ""; {
		turn, err := fetch(curr)
		if err != nil {
			if first {
				return nil, err
			}
			return nil, ErrBrokenChain
		}
		first = false
		history = append(history, turn.LatestTurn.Output...)
		history = append(history, turn.LatestTurn.Input...)
		curr = turn.previousResponseID
	}
	slices.Reverse(history)
	return history, nil
}
