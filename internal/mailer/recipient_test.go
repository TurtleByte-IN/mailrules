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
		{550, "5.1.1 <a@example.com>: Recipient address rejected: User unknown in virtual mailbox table", true},
		{550, "5.1.1 User not listed in the directory", true},
		{550, "5.1.1 <nospam@blocks.example>: user unknown", true},
		{550, "5.1.1 <a@example.com>: undeliverable address: host mx.example.com said: 550 blocked using zen.spamhaus.org", false},
		{550, "5.1.1 rejected by our spam policy", false},
		{550, "5.1.1 Client host [192.0.2.1] refused, see the RBL", false},
		{550, "5.1.1 <a@example.com>: 192.0.2.1 is DNSBL listed", false},
		{550, "5.1.1 your server is on our black list", false},
		{550, "5.1.1 on our Black-List or deny-list", false},
		{550, "5.1.1 <a@example.com>: Recipient address rejected: Access denied", false},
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
