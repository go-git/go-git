package http

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
)

type extraHeaders http.Header

func parseExtraHeaders(lines []string) (extraHeaders, error) {
	if len(lines) == 0 {
		return nil, nil
	}
	headers := make(extraHeaders)
	for _, line := range lines {
		if !httpguts.ValidHeaderFieldValue(line) {
			return nil, errors.New("http transport: invalid extraHeader value")
		}
		name, value, colon := strings.Cut(line, ":")
		if !colon {
			// As with curl, a trailing semicolon requests an empty field.
			var ok bool
			name, ok = strings.CutSuffix(line, ";")
			if !ok {
				continue
			}
		} else {
			value = strings.Trim(value, " \t")
		}
		if !httpguts.ValidHeaderFieldName(name) {
			return nil, errors.New("http transport: invalid extraHeader name")
		}
		name = http.CanonicalHeaderKey(name)
		if colon && value == "" {
			// "Name:" suppresses an implicit header but does not remove
			// earlier explicit values of the same name.
			if _, exists := headers[name]; !exists {
				headers[name] = nil
			}
			continue
		}
		headers[name] = append(headers[name], value)
	}
	return headers, nil
}

// apply runs after authentication. As in Git, explicit Authorization and
// User-Agent fields replace generated ones. Protocol fields follow the
// configured fields, and duplicate configured values remain separate.
func (headers extraHeaders) apply(req *http.Request) *http.Request {
	var original http.Header
	for name, values := range headers {
		// net/http sends Host from Request.Host, not Header.
		if name == "Host" && len(values) > 0 {
			req.Host = values[0]
			continue
		}
		if _, ok := safeHeaders[name]; ok {
			if original == nil {
				original = make(http.Header)
			}
			original[name] = req.Header[name]
		}
		v := slices.Clone(values)
		if name != "Authorization" && name != "User-Agent" {
			v = append(v, req.Header[name]...)
		}
		req.Header[name] = v
	}
	if original != nil {
		return req.WithContext(context.WithValue(req.Context(), originalHeadersKey, original))
	}
	return req
}

// A configured value is private even when it uses a name normally safe
// to trace or forward. Restore only the transport's original values.
func filteredRequestHeaders(req *http.Request) http.Header {
	out := filterHeaders(req.Header)
	original, _ := req.Context().Value(originalHeadersKey).(http.Header)
	for name, values := range original {
		if values == nil {
			delete(out, name)
		} else {
			out[name] = slices.Clone(values)
		}
	}
	return out
}
