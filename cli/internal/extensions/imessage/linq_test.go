package imessage

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

// The example the Standard Webhooks libraries sign in their own tests (libraries/go/webhook_test.go), which Linq follows.
const (
	specSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
	specID     = "msg_p5jXN8AQM9LWM0D4loKWxJek"
	specTS     = "1614265330"
	specBody   = `{"test": 2432232314}`
	specSig    = "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="
)

func specHeader(sig string) http.Header {
	h := http.Header{}
	h.Set("webhook-id", specID)
	h.Set("webhook-timestamp", specTS)
	h.Set("webhook-signature", sig)
	return h
}

func TestVerifyFollowsStandardWebhooks(t *testing.T) {
	at := time.Unix(1614265330, 0)
	if err := Verify(specSecret, specHeader(specSig), []byte(specBody), at.Add(time.Minute)); err != nil {
		t.Fatalf("the specification's example: %v", err)
	}
	// One of several signatures is enough, as when a secret is being rotated.
	if err := Verify(specSecret, specHeader("v1,bm90IGl0 "+specSig), []byte(specBody), at); err != nil {
		t.Fatalf("a second signature: %v", err)
	}
	for name, c := range map[string]struct {
		h    http.Header
		body string
		now  time.Time
		want error
	}{
		"another body":    {specHeader(specSig), `{"test": 1}`, at, nil},
		"another version": {specHeader("v2," + specSig[3:]), specBody, at, nil},
		"no signature":    {specHeader(""), specBody, at, nil},
		"too old":         {specHeader(specSig), specBody, at.Add(MaxSkew + time.Second), ErrStale},
		"from the future": {specHeader(specSig), specBody, at.Add(-MaxSkew - time.Second), ErrStale},
	} {
		err := Verify(specSecret, c.h, []byte(c.body), c.now)
		if err == nil || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := Verify("", specHeader(specSig), []byte(specBody), at); err == nil {
		t.Error("no secret verified")
	}
	// What Sign makes, Verify takes.
	if err := Verify(specSecret, Sign(specSecret, "msg_1", at, []byte("{}")), []byte("{}"), at); err != nil {
		t.Fatal(err)
	}
}

func TestHandlesAreNormalizedAndMasked(t *testing.T) {
	for in, want := range map[string]string{"+1 (415) 555-0101": "+14155550101", " Ada@Example.COM ": "ada@example.com", "+447700900123": "+447700900123"} {
		if got, err := Normalize(in); err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"4155550101", "+0123", "ada@", "", "+1415555010199999"} {
		if _, err := Normalize(bad); err == nil {
			t.Errorf("Normalize(%q) took it", bad)
		}
	}
	if Mask("+14155550101") != "…0101" || Mask("ada@example.com") != "…@example.com" {
		t.Errorf("masked %q %q", Mask("+14155550101"), Mask("ada@example.com"))
	}
}

func TestOnlyAWholeStopWordOptsOut(t *testing.T) {
	for _, s := range []string{"STOP", " stop ", "Opt-Out", "QUIT", "unsubscribe"} {
		if !isStop(s) {
			t.Errorf("%q did not opt out", s)
		}
	}
	for _, s := range []string{"please stop", "stop the deploy", "end of day"} {
		if isStop(s) {
			t.Errorf("%q opted out", s)
		}
	}
}
