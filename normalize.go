package main

import (
	"regexp"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// ---- matching helpers: no network, unit-tested ----

var (
	reFeatBracket = regexp.MustCompile(`(?i)\s*[\(\[]\s*(?:feat\.?|ft\.?|featuring|with)\s+[^\)\]]*[\)\]]\s*$`)
	reFeatTail    = regexp.MustCompile(`(?i)\s+(?:feat\.?|ft\.?|featuring)\s+.+$`)
	reRemaster    = regexp.MustCompile(`(?i)\s*(?:[-–—]\s*|[\(\[]\s*)(?:\d{4}\s+)?(?:digital\s+)?re-?master(?:ed)?(?:\s+(?:version|edition))?(?:\s+\d{4})?\s*[\)\]]?\s*$`)
	reTrailBrk    = regexp.MustCompile(`\s*[\(\[【〔「『][^\)\]】〕」』]*[\)\]】〕」』]\s*$`)
	reLeadBrk     = regexp.MustCompile(`^\s*[\[【〔][^\]】〕]*[\]】〕]\s*`)
	// brackets that name a different recording must never be stripped
	reVersionWord = regexp.MustCompile(`(?i)live|inst|acoustic|remix|\bmix\b|\bver\b|ver\.|version|edit|karaoke|off.?vocal|cover|arrange|demo|ライブ|カラオケ|オフボーカル|カバー|アレンジ|インスト|リミックス`)
	reArtistSplit = regexp.MustCompile(`(?i)\s*(?:[、,&/×;＆]|\s(?:feat\.?|ft\.?|featuring|with|and|x|vs\.?)\s)\s*`)
	reNonWord     = regexp.MustCompile(`[\s\p{P}\p{S}]+`)
)

func nfkc(s string) string { return strings.TrimSpace(norm.NFKC.String(s)) }

// foldKey is for equality tests: width/case/punctuation-insensitive.
func foldKey(s string) string {
	return reNonWord.ReplaceAllString(strings.ToLower(norm.NFKC.String(s)), "")
}

// titleVariants returns the track title from most to least faithful. Each step
// removes decoration that usually is not part of the recording's MusicBrainz title.
func titleVariants(raw string) []string {
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		for _, o := range out {
			if o == s {
				return
			}
		}
		out = append(out, s)
	}
	v0 := nfkc(raw)
	add(v0)
	v1 := strings.TrimSpace(reFeatTail.ReplaceAllString(reFeatBracket.ReplaceAllString(v0, ""), ""))
	add(v1)
	v2 := strings.TrimSpace(reRemaster.ReplaceAllString(v1, ""))
	add(v2)
	v3 := v2
	if m := reTrailBrk.FindString(v3); m != "" && !reVersionWord.MatchString(m) {
		v3 = strings.TrimSpace(strings.TrimSuffix(v3, m))
	}
	if m := reLeadBrk.FindString(v3); m != "" && !reVersionWord.MatchString(m) {
		v3 = strings.TrimSpace(strings.TrimPrefix(v3, m))
	}
	add(v3)
	return out
}

// artistPieces splits a credit such as "A、B feat. C" into its artists.
func artistPieces(raw string) []string {
	var out []string
	for _, p := range reArtistSplit.Split(nfkc(raw), -1) {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		dup := false
		for _, o := range out {
			if o == p {
				dup = true
			}
		}
		if !dup {
			out = append(out, p)
		}
	}
	return out
}
