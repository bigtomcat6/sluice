package jsonstrict

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// legacyCheckNoDuplicateKeys is the pre-rewrite scanner kept only as the
// differential oracle. It must stay byte-for-byte equivalent in behavior to the
// production implementation it replaced: encoding/json token walking on the
// Go 1.25 standard library, including its unpaired-surrogate replacement and
// invalid UTF-8 key normalization.
func legacyCheckNoDuplicateKeys(raw []byte, limits scanLimits) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	scanner := &legacyStrictScanner{dec: dec, limits: limits}
	if err := scanner.value(1); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errTrailingValue
	}
	return nil
}

type legacyStrictScanner struct {
	dec     *json.Decoder
	limits  scanLimits
	members int
	tokens  int
}

func (s *legacyStrictScanner) next() (json.Token, error) {
	s.tokens++
	if s.tokens > s.limits.tokens {
		return nil, ErrTooLarge
	}
	return s.dec.Token()
}

func (s *legacyStrictScanner) value(depth int) error {
	token, err := s.next()
	if err != nil {
		return err
	}
	return s.container(token, depth)
}

func (s *legacyStrictScanner) container(token json.Token, depth int) error {
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	if depth > s.limits.depth {
		return ErrTooDeep
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for s.dec.More() {
			keyToken, err := s.next()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return fmt.Errorf("json object key is not a string")
			}
			s.members++
			if s.members > s.limits.members {
				return ErrTooLarge
			}
			if _, duplicate := seen[key]; duplicate {
				return ErrDuplicateKey
			}
			seen[key] = struct{}{}
			if err := s.value(depth + 1); err != nil {
				return err
			}
		}
		_, err := s.next()
		return err
	case '[':
		for s.dec.More() {
			if err := s.value(depth + 1); err != nil {
				return err
			}
		}
		_, err := s.next()
		return err
	default:
		return fmt.Errorf("json has an unexpected %q delimiter", delim)
	}
}
