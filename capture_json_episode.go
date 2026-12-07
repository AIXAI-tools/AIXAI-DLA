//go:build windows

package main

import (
	"encoding/json"
	"sort"
)

// pageJSONEpisodeForStream looks through captured page JSON responses (newest
// first) for an object that names an episode number (via entryEpisodeNumber)
// and lists streamURL anywhere in its subtree (matched by host and path via
// sameMediaURL). Returns 0 when unknown.
func pageJSONEpisodeForStream(bodies [][]byte, streamURL string) int {
	if streamURL == "" {
		return 0
	}
	for i := len(bodies) - 1; i >= 0; i-- {
		if len(bodies[i]) == 0 {
			continue
		}
		var doc any
		if json.Unmarshal(bodies[i], &doc) != nil {
			continue
		}
		if ep := jsonNodeEpisodeForStream(doc, streamURL, 0); ep > 0 {
			return ep
		}
	}
	return 0
}

func jsonNodeEpisodeForStream(node any, streamURL string, currentEp int) int {
	switch t := node.(type) {
	case map[string]any:
		ep := currentEp
		if n := entryEpisodeNumber(t); n > 0 {
			ep = n
		}
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if found := jsonNodeEpisodeForStream(t[k], streamURL, ep); found > 0 {
				return found
			}
		}
	case []any:
		for _, item := range t {
			if found := jsonNodeEpisodeForStream(item, streamURL, currentEp); found > 0 {
				return found
			}
		}
	case string:
		if currentEp > 0 && sameMediaURL(t, streamURL) {
			return currentEp
		}
	}
	return 0
}
