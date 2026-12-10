package secrets_test

import (
	"bytes"
	"testing"

	"github.com/carlosFattor/AgentAISupport/internal/secrets"
)

func TestParseKeyAcceptsBase64AndHexOfEnoughBytes(t *testing.T) {
	want := bytes.Repeat([]byte{0xAB}, 32)
	for name, in := range map[string]string{
		"hex":          "abababababababababababababababababababababababababababababababab",
		"base64":       "q6urq6urq6urq6urq6urq6urq6urq6urq6urq6urq6s=",
		"base64 nopad": "q6urq6urq6urq6urq6urq6urq6urq6urq6urq6urq6s",
		"padded":       "  q6urq6urq6urq6urq6urq6urq6urq6urq6urq6urq6s=\n",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := secrets.ParseKey(in)
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("got %x, %v", got, err)
			}
		})
	}
}

func TestParseKeyRefusesWeakOrUnreadableKeys(t *testing.T) {
	for name, in := range map[string]string{
		"empty":     "",
		"short hex": "abababab",
		"short b64": "c2hvcnQ=",
		"neither":   "this is not a key!!",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := secrets.ParseKey(in); err == nil {
				t.Error("accepted")
			}
		})
	}
}

func TestSealedSecretsOnlyOpenForTheSameKeyAndRecord(t *testing.T) {
	key := bytes.Repeat([]byte("k"), 32)
	s, err := secrets.NewSealer(key)
	if err != nil {
		t.Fatal(err)
	}
	sealed, nonce, err := s.Seal([]byte("token"), []byte("record-1"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Open(sealed, nonce, []byte("record-1")); err != nil || string(got) != "token" {
		t.Fatalf("open = %q, %v", got, err)
	}
	other, err := secrets.NewSealer(bytes.Repeat([]byte("x"), 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Open(sealed, nonce, []byte("record-1")); err == nil {
		t.Error("opened with another key")
	}
	if _, err := s.Open(sealed, nonce, []byte("record-2")); err == nil {
		t.Error("opened for another record")
	}
	again, nonce2, err := s.Seal([]byte("token"), []byte("record-1"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(sealed, again) || bytes.Equal(nonce, nonce2) {
		t.Error("sealing twice must not repeat nonce or ciphertext")
	}
}
