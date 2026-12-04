package acelive

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
)

// Bencoded values decode to int64, string, []any and map[string]any, and encode from the same.
func bencode(buf *bytes.Buffer, v any) {
	switch v := v.(type) {
	case int64:
		fmt.Fprintf(buf, "i%de", v)
	case string:
		fmt.Fprintf(buf, "%d:%s", len(v), v)
	case []any:
		buf.WriteByte('l')
		for _, x := range v {
			bencode(buf, x)
		}
		buf.WriteByte('e')
	case map[string]any:
		buf.WriteByte('d')
		for _, k := range slices.Sorted(maps.Keys(v)) {
			bencode(buf, k)
			bencode(buf, v[k])
		}
		buf.WriteByte('e')
	default:
		panic(fmt.Sprintf("bencode: unsupported %T", v))
	}
}

var errBdecode = errors.New("malformed bencoding")

// bdecode reads the first value of b; whatever follows it is ignored.
func bdecode(b []byte) (any, error) {
	v, _, err := bdecodeNext(b)
	return v, err
}

func bdecodeNext(b []byte) (any, []byte, error) {
	if len(b) == 0 {
		return nil, nil, fmt.Errorf("%w: unexpected end", errBdecode)
	}
	switch b[0] {
	case 'i':
		end := bytes.IndexByte(b, 'e')
		if end < 0 {
			return nil, nil, fmt.Errorf("%w: unterminated integer", errBdecode)
		}
		n, err := strconv.ParseInt(string(b[1:end]), 10, 64)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %v", errBdecode, err)
		}
		return n, b[end+1:], nil
	case 'l', 'd':
		var items []any
		rest := b[1:]
		for len(rest) > 0 && rest[0] != 'e' {
			v, next, err := bdecodeNext(rest)
			if err != nil {
				return nil, nil, err
			}
			items, rest = append(items, v), next
		}
		if len(rest) == 0 {
			return nil, nil, fmt.Errorf("%w: unterminated %c", errBdecode, b[0])
		}
		if b[0] == 'l' {
			return items, rest[1:], nil
		}
		if len(items)%2 != 0 {
			return nil, nil, fmt.Errorf("%w: dictionary with a key and no value", errBdecode)
		}
		m := make(map[string]any, len(items)/2)
		for i := 0; i < len(items); i += 2 {
			k, ok := items[i].(string)
			if !ok {
				return nil, nil, fmt.Errorf("%w: dictionary key %T", errBdecode, items[i])
			}
			m[k] = items[i+1]
		}
		return m, rest[1:], nil
	default:
		colon := bytes.IndexByte(b, ':')
		if colon < 0 {
			return nil, nil, fmt.Errorf("%w: string with no length", errBdecode)
		}
		n, err := strconv.Atoi(string(b[:colon]))
		if err != nil || n < 0 || n > len(b)-colon-1 {
			return nil, nil, fmt.Errorf("%w: bad string length %q", errBdecode, b[:colon])
		}
		return string(b[colon+1 : colon+1+n]), b[colon+1+n:], nil
	}
}
