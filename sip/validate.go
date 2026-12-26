package sip

import (
	"fmt"
	"strings"
)

// ValidateRequest rejects CR and LF in a request's start line and headers.
// It does not inspect the message body.
func ValidateRequest(m *Request) error {
	if err := validateNoCRLF("request start line", "", m.StartLine()); err != nil {
		return err
	}
	return validateHeadersNoCRLF(&m.headers)
}

// ValidateResponse rejects CR and LF in a response's status line and headers.
// It does not inspect the message body.
func ValidateResponse(m *Response) error {
	if err := validateNoCRLF("response status line", "", m.StartLine()); err != nil {
		return err
	}
	return validateHeadersNoCRLF(&m.headers)
}

// ValidateRespond is an alias for ValidateResponse.
//
// Deprecated: Use ValidateResponse instead.
func ValidateRespond(m *Response) error {
	return ValidateResponse(m)
}

func validateHeadersNoCRLF(hs *headers) error {
	for _, header := range hs.headerOrder {
		if err := validateNoCRLF("header name", header.Name(), header.Name()); err != nil {
			return err
		}
		if err := validateNoCRLF("header value", header.Name(), header.Value()); err != nil {
			return err
		}
	}
	return nil
}

func validateNoCRLF(field string, name string, value string) error {
	if strings.ContainsAny(value, "\r\n") {
		return fmt.Errorf("sip: invalid CRLF in %s %s", field, name)
	}
	return nil
}
