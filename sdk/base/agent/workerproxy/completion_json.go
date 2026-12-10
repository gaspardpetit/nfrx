package workerproxy

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

var errCompletionJSON = errors.New("invalid completion JSON")

// Read only the small top-level fields used by the proxy. The backend handles
// request JSON validation. Discard the other values without retaining their text.
func readCompletionFields(file io.ReadSeeker, fields map[string]any) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	r := bufio.NewReader(file)
	first, err := completionJSONByte(r)
	if err != nil || first != '{' {
		return errCompletionJSON
	}
	seen := make(map[string]bool, len(fields))
	needsField := false
	for field, err := completionJSONByte(r); ; field, err = completionJSONByte(r) {
		if err != nil {
			return err
		}
		if field == '}' && !needsField {
			if _, err := completionJSONByte(r); err != io.EOF {
				return errCompletionJSON
			}
			_, err := file.Seek(0, io.SeekStart)
			return err
		}
		if field != '"' {
			return errCompletionJSON
		}
		key, err := completionJSONValue(r, field, true)
		if err != nil {
			return err
		}
		var name string
		if json.Unmarshal(key, &name) != nil {
			return errCompletionJSON
		}
		sep, err := completionJSONByte(r)
		if err != nil || sep != ':' {
			return errCompletionJSON
		}
		start, err := completionJSONByte(r)
		if err != nil {
			return err
		}
		name = strings.ToLower(name)
		target, keep := fields[name]
		if keep && seen[name] {
			return errCompletionJSON
		}
		if keep {
			seen[name] = true
		}
		value, err := completionJSONValue(r, start, keep)
		if err != nil {
			return err
		}
		if keep && json.Unmarshal(value, target) != nil {
			return errCompletionJSON
		}
		sep, err = completionJSONByte(r)
		if err != nil {
			return err
		}
		needsField = sep == ','
		if sep == '}' {
			if err := r.UnreadByte(); err != nil {
				return err
			}
		} else if sep != ',' {
			return errCompletionJSON
		}
	}
}

func completionJSONByte(r *bufio.Reader) (byte, error) {
	for {
		b, err := r.ReadByte()
		if err != nil || (b != ' ' && b != '\t' && b != '\r' && b != '\n') {
			return b, err
		}
	}
}

// Metadata values are small by contract. Unknown values can be any size.
func completionJSONValue(r *bufio.Reader, b byte, keep bool) ([]byte, error) {
	var value []byte
	depth := 0
	quoted, escaped := false, false
	if b == '}' || b == ']' || b == ',' {
		return nil, errCompletionJSON
	}
	primitive := b != '"' && b != '{' && b != '['
	for {
		if primitive && (b == ',' || b == '}' || b == ' ' || b == '\t' || b == '\r' || b == '\n') {
			if len(value) == 0 && keep {
				return nil, errCompletionJSON
			}
			return value, r.UnreadByte()
		}
		if keep {
			if len(value) >= 16<<10 {
				return nil, errCompletionJSON
			}
			value = append(value, b)
		}
		switch {
		case escaped:
			escaped = false
		case quoted:
			if b == '\\' {
				escaped = true
			}
			if b == '"' {
				quoted = false
				if depth == 0 {
					return value, nil
				}
			}
		case b == '"':
			quoted = true
		case b == '{' || b == '[':
			depth++
		case b == '}' || b == ']':
			depth--
			if depth == 0 {
				return value, nil
			}
		}
		next, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		b = next
	}
}
