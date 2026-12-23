package mailer

import (
	"errors"
	"net/textproto"
	"testing"
)

// Only an answer that says the recipient's address does not exist makes it unusable; any other
// refusal may be our server's or our settings' fault.
func TestRecipientRefusals(t *testing.T) {
	for _, tt := range []struct {
		code int
		msg  string
		want bool
	}{
		{550, "5.1.1 <a@example.com>: no such user", true},
		{550, "5.1.2 domain not found", true},
		{556, "5.1.10 the domain takes no mail", true},
		{550, "no such user", false}, // no enhanced code: it does not say why
		{550, "5.7.1 relaying denied", false},
		{554, "5.7.1 blocked", false},
		{552, "5.2.2 mailbox full", false},
		{550, "5.1.8 bad sender address", false},
		{450, "4.1.1 try again later", false},
		{450, "5.1.1 a temporary answer", false},
	} {
		in := &textproto.Error{Code: tt.code, Msg: tt.msg}
		wrapped := wrap(t.Context(), in)
		err := recipient(in, wrapped)
		if errors.Is(err, ErrAddress) != tt.want || !errors.Is(err, ErrRefused) || err.Error() != wrapped.Error() {
			t.Errorf("%d %s: %v, ErrAddress %v; want %v, ErrRefused and the same text", tt.code, tt.msg, err, errors.Is(err, ErrAddress), tt.want)
		}
	}
}
