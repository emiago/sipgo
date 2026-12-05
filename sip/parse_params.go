package sip

import (
	"strings"
	"unicode"
)

const (
	paramsStateNone = iota
	paramsStateKey
	paramsStateEqual
	paramsStateValue
	paramsStateQuote
)

func addHeaderParam(p *HeaderParams, key, val string, count *int) error {
	if ParseMaxHeaderParams > 0 && *count >= ParseMaxHeaderParams {
		return ErrTooManyHeaderParams
	}
	(*count)++
	if p != nil {
		p.Add(key, val)
	}
	return nil
}

func UnmarshalHeaderParams(s string, seperator rune, ending rune, p *HeaderParams) (n int, err error) {
	count := 0
	var start, sep, quote int = 0, 0, -1
	state := paramsStateKey

	s = strings.TrimLeftFunc(s, unicode.IsSpace) // Remove trailing spaces
	n = len(s)
	for i, c := range s {
		if c == ending {
			n = i
			break
		}

		switch state {
		case paramsStateKey:
			sep = 0
			start = i
			state = paramsStateEqual

		case paramsStateEqual:
			if c == seperator {
				// Add support for empty values
				if err := addHeaderParam(p, s[start:i], "", &count); err != nil {
					return i, err
				}
				state = paramsStateKey
				continue
			}

			if c != '=' {
				continue
			}

			sep = i
			state = paramsStateValue

		case paramsStateValue:
			switch c {
			case '"':
				state = paramsStateQuote
				quote = i
			case seperator:
				if err := addHeaderParam(p, s[start:sep], s[sep+1:i], &count); err != nil {
					return i, err
				}
				start = sep + 1
				state = paramsStateKey
			}
		case paramsStateQuote:
			if c != '"' {
				//End quoute
				continue
			}
			if err := addHeaderParam(p, s[start:], s[quote+1:i], &count); err != nil {
				return i, err
			}
			state = paramsStateKey
		}
	}

	// Do the last one
	if sep > 0 && n >= 0 && (start < sep) {
		if err := addHeaderParam(p, s[start:sep], s[sep+1:n], &count); err != nil {
			return n, err
		}
	}
	// No seperator
	if sep == 0 && start < n && n >= 0 {
		if err := addHeaderParam(p, s[start:], "", &count); err != nil {
			return n, err
		}
	}

	return n, nil
}
