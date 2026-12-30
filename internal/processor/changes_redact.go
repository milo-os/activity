package processor

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// Three checks must all pass before a value is shown. First, its field is
// listed for the object's kind (see safeFields). Second, its position is not
// one that is always hidden (see pathState): Secrets, data, annotations, env,
// command, args, and keys that name credentials. Third, the value itself is a
// number, a boolean, null, or a short, single-line string with a safe shape:
// an identifier or enum, DNS name, IP or CIDR, duration or quantity,
// container image, or a path or URL without credentials or query.
//
// Every other value is shown as hiddenValue, so a change is still visible
// without its content. An object added or removed whole shows only its keys,
// and an array its length, or its items' names when those pass the same three
// checks. The last two checks guard against a field listed
// by mistake; neither can tell a word-like secret from a name, so they are
// never enough on their own.

const (
	// hiddenValue stands in for a value that is not shown.
	hiddenValue = "[hidden]"
	// maxShownStringBytes is the longest string value shown.
	maxShownStringBytes = 64
	// maxShownKeyBytes is the longest key or item name shown in a path.
	maxShownKeyBytes = 128
	// maxShownNumberBytes is the longest number shown.
	maxShownNumberBytes = 15
)

// safeScalar reports whether a scalar has a shape that is safe to show.
func safeScalar(v any) bool {
	switch t := v.(type) {
	case nil, bool, float64:
		return true
	case json.Number:
		return len(t) <= maxShownNumberBytes
	case string:
		return safeString(t)
	}
	return false
}

var (
	identifierRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	imageRE      = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*(?::[0-9]+)?(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)*(?::[A-Za-z0-9_][A-Za-z0-9_.-]*)?$`)
	pathSegRE    = regexp.MustCompile(`^[A-Za-z0-9_.~-]*$`)
	keyRE        = regexp.MustCompile(`^[A-Za-z0-9_.*/-]+$`)
	versionRE    = regexp.MustCompile(`^v[0-9]+(?:(?:alpha|beta)[0-9]*)?$`)
)

var safeURLSchemes = map[string]bool{
	"http": true, "https": true, "grpc": true, "grpcs": true, "h2c": true,
	"ws": true, "wss": true, "tcp": true, "udp": true, "tls": true,
}

// safeString reports whether a string has a safe shape: single-line, at most
// maxShownStringBytes, and an identifier or enum (including DNS names,
// durations and quantities), an IP or CIDR, a container image without
// digest, or a path or URL without credentials, query or fragment; in every
// case with no random-looking parts.
func safeString(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > maxShownStringBytes || isMarker(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r > unicode.MaxASCII {
			return false
		}
	}
	if net.ParseIP(s) != nil {
		return true
	}
	if _, _, err := net.ParseCIDR(s); err == nil {
		return true
	}
	if strings.HasPrefix(s, "*.") && identifierRE.MatchString(s[2:]) {
		return !randomLooking(s[2:])
	}
	if identifierRE.MatchString(s) || (imageRE.MatchString(s) && plausibleImage(s)) {
		return !randomLooking(s)
	}
	if strings.HasPrefix(s, "/") {
		return safePath(s)
	}
	return safeURL(s)
}

// plausibleImage tells an image reference ("nginx:1.27", "ghcr.io/x/y:v2",
// "example.com:8080") from a user:password pair, which has the same shape: a
// name without a / path component must have a version-like tag.
func plausibleImage(s string) bool {
	i := strings.LastIndex(s, ":")
	if i < 0 {
		return true
	}
	name, tag := s[:i], s[i+1:]
	if strings.Contains(name, "/") {
		return true
	}
	if digitsRE.MatchString(tag) {
		// A short number is a version (redis:7); a long one needs a host
		// (example.com:8080), so user:12345 is not shown.
		return len(tag) <= 3 || strings.Contains(name, ".")
	}
	t := strings.TrimPrefix(tag, "v")
	return tag == "latest" || (t != "" && t[0] >= '0' && t[0] <= '9')
}

func safeURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || !safeURLSchemes[strings.ToLower(u.Scheme)] {
		return false
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || strings.ContainsAny(s, "?#@") {
		return false
	}
	host := u.Hostname()
	if net.ParseIP(host) == nil && (!identifierRE.MatchString(host) || randomLooking(host)) {
		return false
	}
	if port := u.Port(); port != "" && !digitsRE.MatchString(port) {
		return false
	}
	return u.Path == "" || safePath(u.Path)
}

// safePath reports whether every segment of a /-separated path is plain and
// not random-looking.
func safePath(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if !pathSegRE.MatchString(seg) || randomLooking(seg) {
			return false
		}
	}
	return true
}

// safeKey reports whether a map key or list item name may appear in a path:
// short, plain (label and annotation keys included) and not random-looking.
func safeKey(s string) bool {
	if s == "" || len(s) > maxShownKeyBytes || isMarker(s) || strings.Contains(s, "//") {
		return false
	}
	return keyRE.MatchString(s) && !randomLooking(s)
}

// randomLooking reports whether s looks like a generated code rather than a
// word, name or version: any alphanumeric run looks generated, or three or
// more runs each mix letters and digits (grouped codes such as
// 7KQ2P-M9X4T-R8W3J, while r5a.2xlarge and e2-standard-4 stay readable).
func randomLooking(s string) bool {
	start, mixed := -1, 0
	for i := 0; i <= len(s); i++ {
		alnum := i < len(s) && isAlnum(s[i])
		switch {
		case alnum && start < 0:
			start = i
		case !alnum && start >= 0:
			tok := s[start:i]
			if randomToken(tok) {
				return true
			}
			if mixesLettersAndDigits(tok) && !versionRE.MatchString(tok) {
				mixed++
				if mixed >= 3 {
					return true
				}
			}
			start = -1
		}
	}
	return false
}

func mixesLettersAndDigits(tok string) bool {
	digit, letter := false, false
	for i := 0; i < len(tok); i++ {
		if tok[i] >= '0' && tok[i] <= '9' {
			digit = true
		} else {
			letter = true
		}
	}
	return digit && letter
}

// letterDigitSwitches counts the places a token switches between letters
// and digits ("1a2b3" switches four times, "r5a" twice).
func letterDigitSwitches(tok string) int {
	n := 0
	for i := 1; i < len(tok); i++ {
		if (tok[i] >= '0' && tok[i] <= '9') != (tok[i-1] >= '0' && tok[i-1] <= '9') {
			n++
		}
	}
	return n
}

func isAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// randomToken reports whether an alphanumeric token looks generated: long, a
// mix of letters and digits (versions aside), or letters with too few vowels
// or too many case changes to be words.
func randomToken(tok string) bool {
	n := len(tok)
	if letterDigitSwitches(tok) >= 4 && !versionRE.MatchString(tok) {
		return true
	}
	if n < 8 {
		return false
	}
	hasDigit, hasLetter := false, false
	for i := 0; i < n; i++ {
		if tok[i] >= '0' && tok[i] <= '9' {
			hasDigit = true
		} else {
			hasLetter = true
		}
	}
	switch {
	case !hasLetter:
		return n > maxShownNumberBytes
	case versionRE.MatchString(tok):
		return false
	case hasDigit:
		return true
	}
	words := camelWords(tok)
	if len(words) > 1 && n/len(words) < 3 {
		return true
	}
	for _, w := range words {
		if len(w) >= 16 || (len(w) >= 10 && vowelRatio(w) < 0.25) {
			return true
		}
	}
	return false
}

// camelWords splits a letters-only token at case changes: "AzureWebJobs" →
// Azure, Web, Jobs; "HTTPServer" → HTTP, Server; all-caps stays one word.
func camelWords(tok string) []string {
	var words []string
	start := 0
	for i := 1; i < len(tok); i++ {
		prevUpper := tok[i-1] >= 'A' && tok[i-1] <= 'Z'
		upper := tok[i] >= 'A' && tok[i] <= 'Z'
		nextLower := i+1 < len(tok) && tok[i+1] >= 'a' && tok[i+1] <= 'z'
		if upper && (!prevUpper || nextLower) {
			words = append(words, tok[start:i])
			start = i
		}
	}
	return append(words, tok[start:])
}

func vowelRatio(w string) float64 {
	vowels := 0
	for _, r := range strings.ToLower(w) {
		if strings.ContainsRune("aeiouy", r) {
			vowels++
		}
	}
	return float64(vowels) / float64(len(w))
}

// summarize renders an object or array added or removed whole without its
// values: an object's keys ({image, name, ports}), or a list's length
// ([3 items]). An item's name is a value too, so a list shows its items' names
// ([web, sidecar]) only when their name field is listed and not hidden. Keys
// and names that are not safe to show read [redacted], as do data-like keys
// under a key naming credentials. st is the state of v's position.
func summarize(v any, st pathState) string {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			if st.credentialBelow && !fieldLikeKey(k) {
				keys = append(keys, redactedSegment)
				continue
			}
			keys = append(keys, shownKey(k))
		}
		sort.Strings(keys)
		return truncate("{"+strings.Join(keys, ", ")+"}", maxStructuredValueBytes)
	case []any:
		if len(t) == 0 {
			return "[]"
		}
		if names, ok := shownItemNames(t, st.itemNameState()); ok {
			return truncate("["+strings.Join(names, ", ")+"]", maxStructuredValueBytes)
		}
		if len(t) == 1 {
			return "[1 item]"
		}
		return fmt.Sprintf("[%d items]", len(t))
	}
	return hiddenValue
}

// shownItemNames returns the names of a list's items, each as shown, when the
// name field (at nameSt) may be shown and every item has a name.
func shownItemNames(list []any, nameSt pathState) ([]string, bool) {
	if !nameSt.shows("") {
		return nil, false
	}
	names := make([]string, 0, len(list))
	for _, item := range list {
		m, _ := item.(map[string]any)
		name, _ := m["name"].(string)
		if name == "" || (isMarker(name) && !isNameMarker(name)) {
			return nil, false
		}
		if !nameSt.shows(name) {
			name = redactedSegment
		}
		names = append(names, shownKey(name))
	}
	return names, true
}

func shownKey(k string) string {
	if safeKey(k) {
		return k
	}
	return redactedSegment
}

// credentialWords mark a key as holding a credential wherever they appear in
// it (after lower-casing and dropping punctuation).
var credentialWords = []string{
	"password", "passwd", "passphrase", "secret", "token", "credential",
	"apikey", "privatekey", "accesskey", "bearer", "authorization", "cookie",
	"connectionstring", "connstring", "accountkey", "license", "passcode",
	"recoverycode", "productkey", "activationcode", "signature",
	"cardnumber", "cvv", "cvc", "iban", "accountnumber",
}

// credentialSuffixes mark a key that ends in one of them (dbpass).
var credentialSuffixes = []string{"pass", "pw", "pwd", "dsn", "psk"}

// credentialKeyWords mark a key that has one of them as a whole word
// (DB_PASS_OLD, basicAuth.pw, ADMIN_PIN, otp).
var credentialKeyWords = []string{"pass", "pw", "pwd", "dsn", "psk", "pin", "otp", "pat", "seed", "salt", "sig"}

// referenceSuffixes mark a key that refers to a credential rather than
// holding one (secretName, tokenRef, passwordPolicy, …).
var referenceSuffixes = []string{
	"name", "names", "ref", "refs", "reference", "selector", "namespace",
	"type", "ttl", "seconds", "duration", "mode", "length",
	"enabled", "publickey", "bypass",
}

// keyMaterialParents mark a parent whose "key" fields are key material.
var keyMaterialParents = []string{
	"tls", "ssl", "ssh", "cert", "crypt", "sign", "jwt", "jwk", "private",
	"secret", "credential", "auth", "pgp", "gpg", "hmac", "stripe", "license",
}

// maxCheckedKeyBytes bounds the keys inspected by name; longer keys are
// treated as sensitive rather than scanned.
const maxCheckedKeyBytes = 256

func isReference(n string) bool {
	for _, suffix := range referenceSuffixes {
		if strings.HasSuffix(n, suffix) {
			return true
		}
	}
	return false
}

// keyWords splits a key into lower-case words at punctuation and camelCase
// boundaries: "DB_PASS_OLD" → db, pass, old; "basicAuthPw" → basic, auth, pw.
func keyWords(key string) []string {
	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	runes := []rune(key)
	for i, r := range runes {
		switch {
		case !unicode.IsLetter(r) && !unicode.IsDigit(r):
			flush()
		case unicode.IsUpper(r) && i > 0 && unicode.IsLower(runes[i-1]):
			flush()
			cur = append(cur, r)
		default:
			cur = append(cur, r)
		}
	}
	flush()
	return words
}

func sensitiveLeafKey(key, parent string) bool {
	if len(key) > maxCheckedKeyBytes {
		return true
	}
	if len(parent) > maxCheckedKeyBytes {
		parent = parent[:maxCheckedKeyBytes]
	}
	n := normalizeKey(key)
	if n == "" || isReference(n) {
		return false
	}
	for _, w := range credentialWords {
		if strings.Contains(n, w) {
			return true
		}
	}
	for _, w := range credentialSuffixes {
		if strings.HasSuffix(n, w) {
			return true
		}
	}
	for _, word := range keyWords(key) {
		for _, w := range credentialKeyWords {
			if word == w {
				return true
			}
		}
	}
	// Authentication values: auth, basicAuth, proxyAuth, authKey.
	if strings.HasSuffix(n, "auth") || strings.HasPrefix(n, "auth") {
		return true
	}
	// Webhook URLs (Slack and the like) embed their token.
	if (strings.HasSuffix(n, "url") || strings.HasSuffix(n, "uri")) &&
		(strings.Contains(n, "webhook") || strings.Contains(strings.ToLower(parent), "webhook")) {
		return true
	}
	if strings.HasSuffix(n, "key") {
		if n != "key" && (strings.HasPrefix(n, "tls") || strings.HasPrefix(n, "ssh") ||
			strings.HasPrefix(n, "signing") || strings.HasPrefix(n, "encryption") ||
			strings.HasPrefix(n, "hmac") || strings.HasPrefix(n, "master") ||
			strings.HasPrefix(n, "shared") || strings.HasPrefix(n, "client")) {
			return true
		}
		p := normalizeKey(parent)
		for _, w := range keyMaterialParents {
			if strings.Contains(p, w) && !strings.HasSuffix(p, "ref") {
				return true
			}
		}
	}
	return false
}

// sensitiveItemName reports whether a list item's name (an environment
// variable, a header) says its value is a credential. Header names such as
// Authorization, X-Auth and X-Api-Key count.
func sensitiveItemName(name string) bool {
	if sensitiveLeafKey(name, "") {
		return true
	}
	n := normalizeKey(name)
	if isReference(n) {
		return false
	}
	return strings.Contains(n, "auth") || strings.Contains(n, "session") ||
		strings.Contains(n, "signature") || strings.HasSuffix(n, "key")
}

// sensitiveAncestorKey reports whether everything under a key may be a
// credential: keys that name one, authentication blocks (auth, basicAuth,
// oauth, auths) and user lists. A bare "secret" key is the Secret volume
// source (secretName, items), not a credential.
func sensitiveAncestorKey(key, parent string) bool {
	if len(key) > maxCheckedKeyBytes {
		return true
	}
	n := normalizeKey(key)
	if n == "secret" || isReference(n) {
		return false
	}
	return strings.HasSuffix(n, "auth") || strings.HasSuffix(n, "auths") || n == "users" ||
		sensitiveLeafKey(key, parent)
}

// normalizeKey lower-cases a key and keeps only letters and digits, so
// api_key, api-key and apiKey compare equal.
func normalizeKey(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for _, r := range strings.ToLower(key) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}
