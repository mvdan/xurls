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
func ipv6AddrMinusEmpty() string {
	return `(?:\b` + h4 + `:(?:` + ipv6BeforeIPv4(1) + ipv4Addr + `\b|` + ipv6WithoutIPv4(1) + `)|` +
		// A leading elision, followed by an IPv4 address (preceded by up to 5 chomps)
		// or up to 7 chomps.
		`\B::(?:` + upTo(5, h4+`:`) + ipv4Addr + `\b|` + h4 + upTo(6, `:`+h4) + `\b))`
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
var AnyScheme = `(?:(?:` + jdbcScheme + `|[a-zA-Z][a-zA-Z0-9.\-+]*)://|` + noAuthorityExp() + `)`

// jdbcScheme matches JDBC schemes with subprotocols, as in "jdbc:mysql://".
const jdbcScheme = `jdbc(?::[a-z0-9.\-]+)+`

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

// anyOf matches any of the strings in lists. It writes them as a trie on their
// common prefixes, which is cheaper to parse and compile than a flat alternation.
func anyOf(lists ...[]string) string {
	strs := slices.Concat(lists...)
	slices.Sort(strs)
	strs = slices.Compact(strs)
	size := len("(?:)")
	for _, s := range strs {
		size += len(s) + len("|")
	}
	var b strings.Builder
	b.Grow(size) // the size of a flat alternation, which the trie rarely exceeds
	b.WriteString("(?:")
	if len(strs) > 0 {
		writeTrie(&b, strs, 0)
	}
	b.WriteByte(')')
	return b.String()
}

// writeTrie writes an expression matching the rest of the sorted and unique strs
// after their first depth bytes, which they all share.
func writeTrie(b *strings.Builder, strs []string, depth int) {
	// Write the common prefix, ending on a rune boundary.
	first, last := strs[0], strs[len(strs)-1]
	n := depth
	for n < len(first) && first[n] == last[n] {
		n++
	}
	for n < len(first) && !utf8.RuneStart(first[n]) {
		n--
	}
	b.WriteString(regexp.QuoteMeta(first[depth:n]))
	// Only the first string, being the shortest, may end here.
	optional := len(first) == n
	if optional {
		strs = strs[1:]
		if len(strs) == 0 {
			return
		}
	}
	// Group the strings by their next rune. Groups which are a single rune
	// go last, so that the parser merges them into one character class.
	b.WriteString("(?:")
	start := b.Len()
	for _, single := range []bool{false, true} {
		for i := 0; i < len(strs); {
			_, size := utf8.DecodeRuneInString(strs[i][n:])
			j := i + 1
			for j < len(strs) && strings.HasPrefix(strs[j][n:], strs[i][n:n+size]) {
				j++
			}
			if single == (len(strs[i]) == n+size && j == i+1) {
				if b.Len() > start {
					b.WriteByte('|')
				}
				writeTrie(b, strs[i:j], n)
			}
			i = j
		}
	}
	b.WriteByte(')')
	if optional {
		b.WriteByte('?')
	}
}

// noAuthorityExp matches a scheme in [SchemesNoAuthority] at the start of a
// word, followed by ":".
func noAuthorityExp() string {
	return `\b` + anyOf(SchemesNoAuthority) + `:`
}

func strictExp() string {
	// Schemes only match at the start of a word, which also saves the engine
	// from starting a thread for every scheme at every position.
	schemes := `(?:(?i)\b(?:` + anyOf(Schemes, SchemesUnofficial) + `|` + jdbcScheme + `)://|` + noAuthorityExp() + `)`
	return schemes + pathCont()
}

func relaxedExp() string {
	// TLDs is sorted, so any Unicode TLDs come after the ASCII ones.
	i := slices.IndexFunc(TLDs, func(tld string) bool { return tld[0] >= utf8.RuneSelf })
	if i < 0 {
		i = len(TLDs)
	}
	asciiTLDs, unicodeTLDs := TLDs[:i], TLDs[i:]
	punycode := `xn--[a-z0-9-]+`

	// Use \b to make sure ASCII TLDs are immediately followed by a word break.
	// We can't do that with unicode TLDs, as they don't see following
	// whitespace as a word break.
	tlds := `(?:(?i)(?:` + punycode + `|` + anyOf(asciiTLDs, PseudoTLDs) + `)\b|` + anyOf(unicodeTLDs) + `)`
	domain := subdomain + tlds

	// See https://www.rfc-editor.org/rfc/rfc6874#section-2 for zone IDs.
	zoneID := `(?:%25[` + unreservedChar + `%]+)?`
	ipv6 := ipv6AddrMinusEmpty()
	hostName := `(?:` + domain + `|\[(?:` + ipv6 + `|::)` + zoneID + `\]|\b` + ipv4Addr + `\b)`
	webURL := hostName + port + `(?:[/?#]` + pathCont() + `|/)?`
	// Leave out scripts written without spaces, such as Han or Thai,
	// so that an email does not take in the text before it.
	// Other scripts such as Hangul or Arabic are left out too, which is a known
	// limitation, but such email addresses are rare in practice.
	atom := `[\p{Latin}\p{Greek}\p{Cyrillic}\p{Inherited}0-9_%\-+]+`
	email := `(?P<relaxedEmail>` + atom + `(?:[.']` + atom + `)*@` + domain + `)`
	return strictExp() + `|` + webURL + `|` + email + `|` + ipv6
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
