package sip

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateMessageNoCRLF(t *testing.T) {
	tests := []struct {
		name  string
		build func() Message
	}{
		{
			name: "genericHeaderValue",
			build: func() Message {
				req := NewRequest(REGISTER, Uri{User: "foo", Host: "example.com"})
				req.AppendHeader(NewHeader("Subject", "injected\r\nContent-Length: 0"))
				return req
			},
		},
		{
			name: "headerName",
			build: func() Message {
				req := NewRequest(REGISTER, Uri{User: "foo", Host: "example.com"})
				req.AppendHeader(NewHeader("Subject\r\nInjected", "value"))
				return req
			},
		},
		{
			name: "requestUriUser",
			build: func() Message {
				return NewRequest(REGISTER, Uri{User: "foo\r\nInjected", Host: "example.com"})
			},
		},
		{
			name: "contactHeaderUri",
			build: func() Message {
				req := NewRequest(REGISTER, Uri{User: "foo", Host: "example.com"})
				req.AppendHeader(&ContactHeader{Address: Uri{User: "alice\r\nInjected", Host: "example.com"}})
				return req
			},
		},
		{
			name: "responseReason",
			build: func() Message {
				return NewResponse(StatusOK, "OK\r\nInjected")
			},
		},
		{
			name: "responseHeaderName",
			build: func() Message {
				res := NewResponse(StatusOK, "OK")
				res.AppendHeader(NewHeader("Subject\r\nInjected", "value"))
				return res
			},
		},
		{
			name: "responseHeaderValue",
			build: func() Message {
				res := NewResponse(StatusOK, "OK")
				res.AppendHeader(NewHeader("Subject", "injected\r\nContent-Length: 0"))
				return res
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var err error
			switch m := tt.build().(type) {
			case *Request:
				err = ValidateRequest(m)
			case *Response:
				err = ValidateResponse(m)
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), "invalid CRLF")
		})
	}
}

func TestValidateMessageAllowsBodyCRLF(t *testing.T) {
	req := NewRequest(MESSAGE, Uri{User: "foo", Host: "example.com"})
	req.SetBody([]byte("line1\r\nline2\r\n"))

	require.NoError(t, ValidateRequest(req))

	res := NewResponse(StatusOK, "OK")
	res.SetBody([]byte("line1\r\nline2\r\n"))
	require.NoError(t, ValidateResponse(res))
}

func TestValidateMessageRejectsIndividualCRAndLF(t *testing.T) {
	for _, newline := range []string{"\r", "\n"} {
		t.Run(newline, func(t *testing.T) {
			req := NewRequest(MESSAGE, Uri{Host: "example.com"})
			req.AppendHeader(NewHeader("Subject", "value"+newline+"Injected"))
			require.Error(t, ValidateRequest(req))

			res := NewResponse(StatusOK, "OK"+newline+"Injected")
			require.ErrorContains(t, ValidateResponse(res), "response status line")
		})
	}
}

func TestValidateRespondCompatibility(t *testing.T) {
	for _, reason := range []string{"OK", "OK\r\nInjected"} {
		res := NewResponse(StatusOK, reason)
		require.Equal(t, ValidateResponse(res), ValidateRespond(res))
	}
}
