// Copyright (c) 2015, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

// Package xurls extracts urls from plain text using regular expressions.
package xurls

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

//go:generate go run ./generate/tldsgen
//go:generate go run ./generate/schemesgen
//go:generate go run ./generate/unicodegen

const (
	// These are based on https://www.rfc-editor.org/rfc/rfc3987#section-2.2
	// but do not match separators anywhere or most punctuation in final position,
	// to avoid creating asymmetries like
	// `Did you know that **<a href="...">https://example.com/**</a> is reserved for documentation?`
	// from `Did you know that **https://example.com/** is reserved for documentation?`.
	unreservedChar      = `a-zA-Z0-9\-._~`
	endUnreservedChar   = `a-zA-Z0-9\-_~`
	midSubDelimChar     = `!$&'*+,;=`
	endSubDelimChar     = `$&+=`
	midIPathSegmentChar = unreservedChar + `%` + midSubDelimChar + `:@` + allowedUcsChar
	endIPathSegmentChar = endUnreservedChar + `%` + endSubDelimChar + `@` + allowedUcsCharMinusPunc
	iPrivateChar        = `\x{E000}-\x{F8FF}\x{F0000}-\x{FFFFD}\x{100000}-\x{10FFFD}`
	midIChar            = `/?#` + midIPathSegmentChar + iPrivateChar
	endIChar            = `/#` + endIPathSegmentChar + iPrivateChar

	letter  = `\p{L}`
	mark    = `\p{M}`
	number  = `\p{N}`
	iriChar = letter + mark + number
	// iri repeats the first class rather than adding a final copy,
	// so that fewer threads test the large class at each position.
	iri       = `[` + iriChar + `]+(?:[\-_]+[` + iriChar + `]+)*`
	subdomain = `(?:` + iri + `\.)+`
	octet     = `(?:25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9][0-9]|[0-9])`
	ipv4Addr  = octet + `\.` + octet + `\.` + octet + `\.` + octet

	// h4 matches a 16-bit hexadecimal "chomp" in an IPv6 address.
	h4   = `[0-9a-fA-F]{1,4}`
	port = `(?::[0-9]+)?`
)

// ipv6AddrMinusEmpty matches an IPv6 address as described in
// https://datatracker.ietf.org/doc/html/rfc4291#section-2.2,
// made of eight 16-bit hexadecimal "chomps", where the last two may be written
// as an IPv4 address, and a `::` elision may replace one or more of them.
// It leaves out `::`, the empty address.
// Word boundaries at either end avoid matching within code like `std::cout`.
//
// The expression is a trie on the leading chomps, to keep it small.
// It comes in two parts, so that callers can share the leading boundary:
// addresses starting with a chomp, to follow `\b`, and the rest after
// a leading elision, to follow `\B::`.
func ipv6AddrMinusEmpty() (chomp, afterElision string) {
	chomp = h4 + `:(?:` + ipv6BeforeIPv4(1) + ipv4Addr + `\b|` + ipv6WithoutIPv4(1) + `)`
	// An IPv4 address (preceded by up to 5 chomps) or up to 7 chomps.
	afterElision = `(?:` + upTo(5, h4+`:`) + ipv4Addr + `\b|` + h4 + upTo(6, `:`+h4) + `\b)`
	return chomp, afterElision
}

// ipv6BeforeIPv4 matches what follows k leading chomps in an IPv6 address
// ending in an IPv4 address, up to the IPv4 address.
func ipv6BeforeIPv4(k int) string {
	if k == 6 {
		return ""
	}
	// Another chomp, or an elision followed by up to 5-k chomps.
	return `(?:` + h4 + `:` + ipv6BeforeIPv4(k+1) + `|:` + upTo(5-k, h4+`:`) + `)`
}

// ipv6WithoutIPv4 matches what follows k leading chomps in an IPv6 address
// not ending in an IPv4 address.
func ipv6WithoutIPv4(k int) string {
	if k == 7 {
		// A final chomp, or a final elision.
		return `(?:` + h4 + `\b|:\B)`
	}
	// Another chomp, or an elision either final or followed by up to 7-k chomps.
	return `(?:` + h4 + `:` + ipv6WithoutIPv4(k+1) + `|:(?:\B|` + h4 + upTo(6-k, `:`+h4) + `\b))`
}

// upTo matches exp repeated up to n times.
func upTo(n int, exp string) string {
	if n == 0 {
		return ""
	}
	return `(?:` + exp + `){0,` + strconv.Itoa(n) + `}`
}

// pathCont matches the rest of a URL after its scheme or host.
func pathCont() string {
	return `(?:[` + midIChar + `]*(?:` + balanced(3) + `|` + balancedUcs() + `|[` + endIChar + `]))+`
}

// balanced matches ASCII brackets in balanced pairs, nested up to depth levels.
func balanced(depth int) string {
	inner := ""
	if depth > 1 {
		inner = `|` + balanced(depth-1)
	}
	return `\((?:[` + midIChar + `]` + inner + `)*\)|` +
		`\[(?:[` + midIChar + `]` + inner + `)*\]|` +
		`\{(?:[` + midIChar + `]` + inner + `)*\}`
}

// balancedUcs matches the pairs in [ucsBracketPairs], which may contain
// balanced ASCII brackets.
func balancedUcs() string {
	pairs := []rune(ucsBracketPairs)
	inner := `(?:[` + midIChar + `]|` + balanced(1) + `)*`
	var b strings.Builder
	for i := 0; i < len(pairs); i += 2 {
		if i > 0 {
			b.WriteByte('|')
		}
		b.WriteRune(pairs[i])
		b.WriteString(inner)
		b.WriteRune(pairs[i+1])
	}
	return b.String()
}

// AnyScheme can be passed to [StrictMatchingScheme] to match any scheme
// followed by "://", including JDBC subprotocols, as well as the schemes
// in [SchemesNoAuthority] followed by ":" at the start of a word.
// It is built at init time, so later changes to [SchemesNoAuthority] do not
// affect it.
var AnyScheme = `(?:(?:jdbc` + jdbcSubprotocols + `|[a-zA-Z][a-zA-Z0-9.\-+]*)://|\b` + anyOf(SchemesNoAuthority) + `:)`

// jdbcSubprotocols matches JDBC subprotocols, as in "jdbc:mysql://".
const jdbcSubprotocols = `(?::[a-z0-9.\-]+)+`

// SchemesNoAuthority is a sorted list of some well-known url schemes that are
// followed by ":" instead of "://". The list includes both officially
// registered and unofficial schemes.
var SchemesNoAuthority = []string{
	`bitcoin`, // Bitcoin
	`cid`,     // Content-ID
	`file`,    // Files
	`geo`,     // Geographic location
	`magnet`,  // Torrent magnets
	`mailto`,  // Mail
	`matrix`,  // Matrix
	`mid`,     // Message-ID
	`nano`,    // Nano (XNO) payments
	`sms`,     // SMS
	`tel`,     // Telephone
	`xmpp`,    // XMPP
}

// SchemesUnofficial is a sorted list of some well-known url schemes which
// aren't officially registered just yet. They tend to correspond to software.
//
// Mostly collected from https://en.wikipedia.org/wiki/List_of_URI_schemes#Unofficial_but_common_URI_schemes.
var SchemesUnofficial = []string{
	`gemini`,        // gemini
	`jdbc`,          // Java database Connectivity
	`moz-extension`, // Firefox extension
	`postgres`,      // PostgreSQL (short form)
	`postgresql`,    // PostgreSQL
	`slack`,         // Slack
	`zoommtg`,       // Zoom (desktop)
	`zoomus`,        // Zoom (mobile)
}

// The regular expressions are compiled when the API is first called.
// Any subsequent calls will use the same regular expression pointers.
//
// We do not need to make a copy of them for each API call,
// as Copy is now only useful if one copy calls Longest but not another,
// and we always call Longest after compiling the regular expression.
var (
	strictRe   *regexp.Regexp
	strictInit sync.Once

	relaxedRe   *regexp.Regexp
	relaxedInit sync.Once
)

// anyOf matches any of the strings in lists.
func anyOf(lists ...[]string) string {
	strs := slices.Concat(lists...)
	entries := make([]trieEntry, len(strs))
	for i, s := range strs {
		entries[i].str = s
	}
	return trie(entries, regexp.QuoteMeta)
}

// trieEntry is a string to match literally, followed by an expression.
type trieEntry struct {
	str, tail string
}

// trie matches any of the entries, sorting them in place, as a trie on their
// common prefixes, which is cheaper to parse and compile than a flat alternation.
// Strings are written with quote, and entries with the same string have their
// tails merged as alternatives.
func trie(entries []trieEntry, quote func(string) string) string {
	// A stable sort is cheaper on lists which are mostly sorted already.
	slices.SortStableFunc(entries, func(a, b trieEntry) int {
		if a.str != b.str {
			return strings.Compare(a.str, b.str)
		}
		return strings.Compare(a.tail, b.tail)
	})
	entries = slices.Compact(entries)
	merged := entries[:0]
	for _, e := range entries {
		if n := len(merged); n > 0 && merged[n-1].str == e.str {
			merged[n-1].tail = `(?:` + merged[n-1].tail + `|` + e.tail + `)`
		} else {
			merged = append(merged, e)
		}
	}
	entries = merged
	size := len("(?:)")
	for _, e := range entries {
		size += len(e.str) + len(e.tail) + len("|")
	}
	var b strings.Builder
	b.Grow(size) // the size of a flat alternation, which the trie rarely exceeds
	b.WriteString("(?:")
	if len(entries) > 0 {
		writeTrie(&b, entries, 0, false, quote)
	}
	b.WriteByte(')')
	return b.String()
}

// writeTrie writes an expression matching the rest of the entries after the
// first depth bytes of their strings, which they all share.
// If tailDone is set, their tails are left for the caller to write.
func writeTrie(b *strings.Builder, entries []trieEntry, depth int, tailDone bool, quote func(string) string) {
	// Write the common prefix, ending on a rune boundary.
	first, last := entries[0].str, entries[len(entries)-1].str
	n := depth
	for n < len(first) && first[n] == last[n] {
		n++
	}
	for n < len(first) && !utf8.RuneStart(first[n]) {
		n--
	}
	b.WriteString(quote(first[depth:n]))
	// A tail shared by all entries is written once at the end.
	tail := ""
	if !tailDone && !slices.ContainsFunc(entries, func(e trieEntry) bool { return e.tail != entries[0].tail }) {
		tail, tailDone = entries[0].tail, true
	}
	// Only the first string, being the shortest, may end here,
	// in which case its own tail is an alternative to the rest.
	end := ""
	optional := len(first) == n
	if optional {
		if !tailDone {
			end = entries[0].tail
			optional = end == ""
		}
		entries = entries[1:]
		if len(entries) == 0 {
			b.WriteString(tail)
			return
		}
	}
	// Group the entries by their next rune. Groups which are a single rune
	// go last, so that the parser merges them into one character class.
	b.WriteString("(?:")
	start := b.Len()
	b.WriteString(end)
	for _, single := range []bool{false, true} {
		for i := 0; i < len(entries); {
			s := entries[i].str
			_, size := utf8.DecodeRuneInString(s[n:])
			j := i + 1
			// Comparing the first byte avoids most calls to HasPrefix.
			for j < len(entries) && entries[j].str[n] == s[n] && strings.HasPrefix(entries[j].str[n:], s[n:n+size]) {
				j++
			}
			isSingle := len(s) == n+size && j == i+1 && (tailDone || entries[i].tail == "")
			if single == isSingle {
				if b.Len() > start {
					b.WriteByte('|')
				}
				writeTrie(b, entries[i:j], n, tailDone, quote)
			}
			i = j
		}
	}
	b.WriteByte(')')
	if optional {
		b.WriteByte('?')
	}
	b.WriteString(tail)
}

// schemeURLExp matches a URL with a scheme followed by "://" or ":",
// after a word boundary which callers add.
// All schemes share one trie, as the engine starts a thread for every
// alternative at each word boundary, which dominates the cost of matching.
func schemeURLExp() string {
	var entries []trieEntry
	for _, s := range slices.Concat(Schemes, SchemesUnofficial) {
		entries = append(entries, trieEntry{s, `://`})
	}
	for _, s := range SchemesNoAuthority {
		entries = append(entries, trieEntry{s, `:`})
	}
	entries = append(entries, trieEntry{"jdbc", jdbcSubprotocols + `://`})
	// Under (?i), k and s fold to three runes each, which match faster
	// as classes than as folded literals.
	fold := strings.NewReplacer("k", "[k]", "K", "[K]", "s", "[s]", "S", "[S]")
	quote := func(s string) string { return fold.Replace(regexp.QuoteMeta(s)) }
	return `(?i:` + trie(entries, quote) + `)` + pathCont()
}

func strictExp() string {
	return `\b` + schemeURLExp()
}

func relaxedExp() string {
	// TLDs is sorted, so any Unicode TLDs come after the ASCII ones.
	i := slices.IndexFunc(TLDs, func(tld string) bool { return tld[0] >= utf8.RuneSelf })
	if i < 0 {
		i = len(TLDs)
	}
	asciiTLDs, unicodeTLDs := TLDs[:i], TLDs[i:]
	punycode := `xn--[a-z0-9-]+`

	// ASCII TLDs must be followed by a word break. Unicode TLDs can't be,
	// as they don't see following whitespace as a word break.
	// As a TLD follows a dot, a word break before it also tells which trie can
	// match, sparing the engine threads for the other. TLDs starting with 'k' or
	// 's' stay ungated, as those also fold to the non-word Kelvin and long s signs.
	// No Unicode TLD starts with a character which folds to a word character.
	var gated, ungated []string
	for _, tld := range slices.Concat(asciiTLDs, PseudoTLDs) {
		if c := tld[0]; 'a' <= c && c <= 'z' && c != 'k' && c != 's' {
			gated = append(gated, tld)
		} else {
			ungated = append(ungated, tld)
		}
	}
	tlds := `(?:(?i)\b(?:` + punycode + `|` + anyOf(gated) + `)\b|` + anyOf(ungated) + `\b|\B` + anyOf(unicodeTLDs) + `)`
	domain := subdomain + tlds

	// See https://www.rfc-editor.org/rfc/rfc6874#section-2 for zone IDs.
	zoneID := `(?:%25[` + unreservedChar + `%]+)?`
	v6Chomp, v6AfterElision := ipv6AddrMinusEmpty()
	hostName := `(?:` + domain + `|\[(?:` + v6Chomp + `|::` + v6AfterElision + `?)` + zoneID + `\]|\b` + ipv4Addr + `\b)`
	webURL := hostName + port + `(?:[/?#]` + pathCont() + `|/)?`
	// Leave out scripts written without spaces, such as Han or Thai,
	// so that an email does not take in the text before it.
	// Other scripts such as Hangul or Arabic are left out too, which is a known
	// limitation, but such email addresses are rare in practice.
	atom := `[\p{Latin}\p{Greek}\p{Cyrillic}\p{Inherited}0-9_%\-+]+`
	email := `(?P<relaxedEmail>` + atom + `(?:[.']` + atom + `)*@` + domain + `)`
	// Strict and bare IPv6 addresses share a word boundary,
	// as each boundary is tested at every position.
	return `\b(?:` + schemeURLExp() + `|` + v6Chomp + `)|` + webURL + `|` + email + `|\B::` + v6AfterElision
}

// Strict produces a regexp that matches any URL with a scheme in the
// [Schemes], [SchemesUnofficial], or [SchemesNoAuthority] lists.
func Strict() *regexp.Regexp {
	strictInit.Do(func() {
		strictRe = regexp.MustCompile(strictExp())
		strictRe.Longest()
	})
	return strictRe
}

// Relaxed produces a regexp that matches any URL matched by [Strict], plus any
// URL or email address with no scheme.
//
// Email addresses without a scheme match the `relaxedEmail` subexpression,
// which can be used to filter them as needed.
func Relaxed() *regexp.Regexp {
	relaxedInit.Do(func() {
		relaxedRe = regexp.MustCompile(relaxedExp())
		relaxedRe.Longest()
	})
	return relaxedRe
}

// StrictMatchingScheme produces a regexp similar to [Strict], but requiring that
// the scheme match the given regular expression. See [AnyScheme] too.
//
// The expression matches case-insensitively and has no left boundary,
// so "https?://" also matches within "xhttps://example.com".
func StrictMatchingScheme(exp string) (*regexp.Regexp, error) {
	strictMatching := `(?i)(?:` + exp + `)(?-i)` + pathCont()
	re, err := regexp.Compile(strictMatching)
	if err != nil {
		return nil, err
	}
	re.Longest()
	return re, nil
}
