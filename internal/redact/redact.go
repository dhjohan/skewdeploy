// Package redact bounds and sanitizes untrusted text before it is persisted
// into durable run state, events, ledger entries, reports, or logs.
//
// The package is pure: it performs no I/O, executes no process, and never
// returns unbounded, unredacted, or partially sanitized data. Anything that
// cannot be sanitized is replaced by a fixed placeholder rather than passed
// through, so a redaction miss fails closed.
//
// The credential scan always runs before any truncation, so a credential that
// straddles a length bound is redacted whole and can never survive as a
// severed fragment; bounding only ever trims already-sanitized text.
package redact

import (
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Bounded-output and sanitization limits.
const (
	// defaultMaxStringLen bounds any single sanitized string.
	defaultMaxStringLen = 512
	// MaxDepth bounds nested containers before sanitization gives up.
	MaxDepth = 8
	// MaxMapKeys bounds a sanitized mapping.
	MaxMapKeys = 64
	// MaxSliceItems bounds a sanitized sequence.
	MaxSliceItems = 256
)

const (
	placeholderRedacted = "[REDACTED]"
	placeholderDepth    = "[MAX_DEPTH]"
	placeholderInvalid  = "[UNSUPPORTED]"
	truncatedSuffix     = "[truncated]"
	// replacementRune is the Unicode replacement character, substituted for
	// every invalid UTF-8 byte sequence so sanitized output is always valid
	// UTF-8. It matches what encoding/json and strings.ToValidUTF8 use.
	replacementRune = "\uFFFD"
)

// sanitizeUTF8 replaces every invalid UTF-8 sequence with the replacement
// character, so a sanitized string is always valid UTF-8. Valid input (which
// includes any legitimate U+FFFD) is returned unchanged. This runs first so
// every downstream step — control stripping, the credential scan, and the
// bound — operates on well-formed text, and so persisted output is guaranteed
// valid: the durable store treats invalid UTF-8 in a record as corruption.
func sanitizeUTF8(s string) string {
	return strings.ToValidUTF8(s, replacementRune)
}

// secretKeyDenylist matches credential-like mapping and struct field names
// at any nesting depth. Matching is case-insensitive substring matching so a
// miss cannot silently persist a secret.
var secretKeyDenylist = []string{
	"password",
	"passwd",
	"pwd",
	"passphrase",
	"secret",
	"token",
	"apikey",
	"api_key",
	"api-key",
	"accesskey",
	"access_key",
	"access-key",
	"secretkey",
	"secret_key",
	"secret-key",
	"privatekey",
	"private_key",
	"private-key",
	"clientsecret",
	"client_secret",
	"authorization",
	"auth_token",
	"auth-token",
	"credential",
	"session",
	"cookie",
	"dsn",
	"database_url",
	"database-url",
	"db_url",
	"db-url",
	"connectionstring",
	"connection_string",
	"connection-string",
	"bearer",
	"jwt",
	"signature",
	"private",
	"cert",
	"certificate",
	"salt",
}

// secretValuePatterns detect credential shapes inside free text. Each
// replacement is the fixed redacted placeholder.
var secretValuePatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN[ A-Z0-9]*PRIVATE KEY-----[\s\S]*?-----END[ A-Z0-9]*PRIVATE KEY-----`),
	regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.\-]*://[^\s:/@]{1,128}:[^@]{1,512}@[^\s]{1,512}`),
	regexp.MustCompile(`(?i)\b(password|passwd|pwd|passphrase|secret|token|apikey|api[_-]?key|access[_-]?key|secret[_-]?key|private[_-]?key|client[_-]?secret|authorization|auth[_-]?token|bearer|jwt|dsn|database[_-]?url|db[_-]?url|connection[_-]?string|credentials?)\s*[:=]\s*("[^"]*"|'[^']*'|[^,;]*)`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{16,}\b`),
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{35}\b`),
	regexp.MustCompile(`\bglpat-[A-Za-z0-9_\-]{20,}\b`),
	regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}\b`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}\b`),
}

// isSecretKey reports whether a mapping or struct field name is
// credential-like.
func isSecretKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "" {
		return false
	}
	for _, needle := range secretKeyDenylist {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// stripControls removes control characters, including NUL, newline, and
// carriage return, so untrusted text cannot forge a ledger line or a log
// record.
func stripControls(s string) string {
	if !strings.ContainsFunc(s, isControl) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if isControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isControl(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f)
}

// bound truncates one string to maxLen runes, appending a fixed suffix when
// truncation happens. The result never exceeds maxLen runes.
func bound(s string, maxLen int) string {
	if maxLen <= 0 {
		maxLen = defaultMaxStringLen
	}
	if utf8.RuneCountInString(s) <= maxLen {
		return s
	}
	if maxLen <= len(truncatedSuffix) {
		return firstRunes(s, maxLen)
	}
	return firstRunes(s, maxLen-len(truncatedSuffix)) + truncatedSuffix
}

// firstRunes returns the first count runes of s. It advances by the decoded
// rune width rather than utf8.RuneLen: an invalid byte decodes as one byte
// (RuneError of size 1), so end can never run past len(s). The previous
// version added utf8.RuneLen(RuneError)==3 for each invalid byte while range
// advanced one byte at a time, so an invalid-UTF-8 string longer than the
// bound computed an end beyond the string and s[:end] panicked.
func firstRunes(s string, count int) string {
	if count <= 0 {
		return ""
	}
	end := 0
	for seen := 0; seen < count && end < len(s); {
		_, size := utf8.DecodeRuneInString(s[end:])
		end += size
		seen++
	}
	return s[:end]
}

// scanSecrets replaces every credential shape with the fixed placeholder.
func scanSecrets(s string) string {
	for _, pattern := range secretValuePatterns {
		s = pattern.ReplaceAllString(s, placeholderRedacted)
	}
	return s
}

// RedactBound sanitizes one untrusted string to at most maxLen runes.
//
// Invalid UTF-8 is replaced first so every later step sees well-formed text
// and the result is guaranteed valid UTF-8. The credential scan runs before
// the bound, never after: truncating first could sever a credential at the
// boundary so the credential-shape scan no longer matched it, and a partial
// credential would reach the output. Scanning the whole string first
// guarantees every credential is seen intact and replaced, so the subsequent
// bound can only trim already-sanitized text.
func RedactBound(s string, maxLen int) string {
	s = sanitizeUTF8(s)
	s = stripControls(s)
	s = scanSecrets(s)
	return bound(s, maxLen)
}

// RedactString sanitizes one untrusted string to the default bound.
func RedactString(s string) string {
	return RedactBound(s, defaultMaxStringLen)
}

// RedactValue sanitizes an arbitrary nested value. Mappings, sequences,
// structs, and strings are sanitized recursively; secret-like keys and
// field names are replaced outright. Anything that cannot be represented
// safely becomes a fixed placeholder.
func RedactValue(v any) any {
	return redactValue(v, 0)
}

func redactValue(v any, depth int) any {
	if depth > MaxDepth {
		return placeholderDepth
	}
	if v == nil {
		return nil
	}
	if t, ok := v.(time.Time); ok {
		return t
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.String:
		return RedactString(rv.String())
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return nil
		}
		return redactValue(rv.Elem().Interface(), depth+1)
	case reflect.Map:
		if rv.IsNil() {
			return nil
		}
		out := make(map[string]any, min(rv.Len(), MaxMapKeys))
		keys := 0
		iter := rv.MapRange()
		for iter.Next() {
			if keys >= MaxMapKeys {
				break
			}
			keys++
			key, ok := iter.Key().Interface().(string)
			if !ok {
				key = bound(stripControls(anyToString(iter.Key().Interface())), defaultMaxStringLen)
			}
			if isSecretKey(key) {
				out[RedactString(key)] = placeholderRedacted
				continue
			}
			out[RedactString(key)] = redactValue(iter.Value().Interface(), depth+1)
		}
		return out
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return nil
		}
		size := rv.Len()
		if size > MaxSliceItems {
			size = MaxSliceItems
		}
		out := make([]any, 0, size)
		for i := 0; i < size; i++ {
			out = append(out, redactValue(rv.Index(i).Interface(), depth+1))
		}
		return out
	case reflect.Struct:
		out := make(map[string]any, rv.NumField())
		rt := rv.Type()
		for i := 0; i < rt.NumField(); i++ {
			field := rt.Field(i)
			if field.PkgPath != "" {
				continue
			}
			name := jsonFieldName(field)
			if name == "" {
				continue
			}
			if isSecretKey(name) {
				out[name] = placeholderRedacted
				continue
			}
			out[name] = redactValue(rv.Field(i).Interface(), depth+1)
		}
		return out
	case reflect.Invalid:
		return placeholderInvalid
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32,
		reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16,
		reflect.Uint32, reflect.Uint64, reflect.Uintptr, reflect.Float32,
		reflect.Float64, reflect.Complex64, reflect.Complex128, reflect.Chan,
		reflect.Func, reflect.UnsafePointer:
		return v
	default:
		return v
	}
}

func jsonFieldName(field reflect.StructField) string {
	if field.Anonymous {
		return ""
	}
	tag := field.Tag.Get("json")
	if tag == "-" {
		return ""
	}
	name := tag
	if idx := strings.IndexByte(tag, ','); idx >= 0 {
		name = tag[:idx]
	}
	if name == "" {
		name = field.Name
	}
	return RedactString(name)
}

func anyToString(v any) string {
	switch typed := v.(type) {
	case string:
		return typed
	case int, int8, int16, int32, int64:
		return strconv.FormatInt(reflect.ValueOf(typed).Int(), 10)
	case uint, uint8, uint16, uint32, uint64:
		return strconv.FormatUint(reflect.ValueOf(typed).Uint(), 10)
	case bool:
		return strconv.FormatBool(typed)
	case float32, float64:
		return strconv.FormatFloat(reflect.ValueOf(typed).Float(), 'g', -1, 64)
	default:
		return placeholderInvalid
	}
}
