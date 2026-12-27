package whatsapp

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
)

func TestSendErrorExplainsUnknownRecipient(t *testing.T) {
	cause := fmt.Errorf("%w: no LID found for 5521900000001@s.whatsapp.net from server", whatsmeow.ErrRecipientNotOnWhatsApp)
	err := sendError("5521900000001@s.whatsapp.net", cause)
	if !errors.Is(err, whatsmeow.ErrRecipientNotOnWhatsApp) {
		t.Errorf("%v does not wrap ErrRecipientNotOnWhatsApp", err)
	}
	for _, want := range []string{"5521900000001@s.whatsapp.net", "nothing was sent", "check_numbers"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}

	other := errors.New("timed out")
	if got := sendError("x", other); got != other {
		t.Errorf("unrelated error changed to %v", got)
	}
}
