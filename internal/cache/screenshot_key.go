package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strconv"
	"strings"
)

// ScreenshotKey identifies a rendered capture.
//
// Identity is the URL plus the two parameters that change the pixels: whether the
// whole page was captured and how wide the viewport was. Serving a 640px render to
// a caller that asked for 1920 would be the wrong picture, so the width is part of
// the key rather than a cache-invalidating detail.
func ScreenshotKey(rawURL string, fullPage bool, width int) string {
	sum := sha256.Sum256([]byte(normalizeScreenshotURL(rawURL) + "|" +
		strconv.FormatBool(fullPage) + "|" + strconv.Itoa(width)))
	return "shot:" + hex.EncodeToString(sum[:])
}

// normalizeScreenshotURL lowercases only the scheme and the host: they are
// case-insensitive by RFC 3986, while the path and query are not. Two pages that
// differ by path case render differently, and sharing one PNG between them would be
// a wrong answer that no header admits to.
func normalizeScreenshotURL(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	return u.String()
}
