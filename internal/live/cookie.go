package live

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	curlHeaderRE = regexp.MustCompile(`(?is)\bcookie\s*:\s*(?:'([^']*)'|"([^"]*)"|([^\r\n]+))`)
	curlFlagRE   = regexp.MustCompile(`(?is)(?:-b|--cookie)\s+(?:'([^']*)'|"([^"]*)"|([^\s]+))`)
)

// ParseCookies accepts a JSON object, a JSON array of cookie objects, a
// Netscape cookies.txt file, a cookie header, or a cURL command copied from
// browser devtools. It never logs cookie values.
func ParseCookies(data []byte) (map[string]string, error) {
	raw := strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff"))
	if raw == "" {
		return nil, errors.New("cookie file is empty")
	}
	if raw[0] == '{' || raw[0] == '[' {
		return parseCookiesJSON([]byte(raw))
	}
	if m := curlHeaderRE.FindStringSubmatch(raw); m != nil {
		return parseCookieHeader(firstNonEmpty(m[1:]))
	}
	if m := curlFlagRE.FindStringSubmatch(raw); m != nil {
		return parseCookieHeader(firstNonEmpty(m[1:]))
	}
	if looksNetscape(raw) {
		return parseNetscape(raw)
	}
	return parseCookieHeader(raw)
}

func firstNonEmpty(values []string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func parseCookiesJSON(data []byte) (map[string]string, error) {
	var object map[string]any
	if err := json.Unmarshal(data, &object); err == nil {
		if nested, ok := object["cookies"]; ok {
			if list, ok := nested.([]any); ok {
				return parseCookieObjects(list)
			}
		}
		out := make(map[string]string, len(object))
		for name, value := range object {
			name = strings.ToLower(strings.TrimSpace(name))
			if name == "" || value == nil {
				continue
			}
			switch v := value.(type) {
			case string:
				out[name] = strings.TrimSpace(v)
			case float64:
				out[name] = fmt.Sprintf("%.0f", v)
			case bool:
				out[name] = fmt.Sprint(v)
			}
		}
		if len(out) == 0 {
			return nil, errors.New("no cookies in JSON object")
		}
		return out, nil
	}
	var list []any
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("parse cookie JSON: %w", err)
	}
	return parseCookieObjects(list)
}

func parseCookieObjects(list []any) (map[string]string, error) {
	out := make(map[string]string, len(list))
	for _, item := range list {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		var name, value string
		for key, raw := range obj {
			switch strings.ToLower(key) {
			case "name":
				name = strings.TrimSpace(fmt.Sprint(raw))
			case "value":
				value = strings.TrimSpace(fmt.Sprint(raw))
			}
		}
		if name != "" && value != "" {
			out[strings.ToLower(name)] = value
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no name/value cookies in JSON array")
	}
	return out, nil
}

func parseCookieHeader(header string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.Split(header, ";") {
		part = strings.TrimSpace(strings.Trim(part, `'"`))
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		name = strings.ToLower(strings.TrimSpace(name))
		value = strings.TrimSpace(strings.Trim(value, `"`))
		if name != "" && value != "" {
			out[name] = value
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no cookies found in header")
	}
	return out, nil
}

func looksNetscape(raw string) bool {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || (strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "#HttpOnly_")) {
			continue
		}
		if len(strings.Split(line, "\t")) >= 7 {
			return true
		}
	}
	return false
}

func parseNetscape(raw string) (map[string]string, error) {
	out := map[string]string{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#HttpOnly_") {
			line = strings.TrimPrefix(line, "#HttpOnly_")
		} else if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 7 {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(fields[5]))
		value := strings.TrimSpace(fields[6])
		if name != "" && value != "" {
			out[name] = value
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no cookies found in Netscape file")
	}
	return out, nil
}
