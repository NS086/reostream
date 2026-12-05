package hap

import (
	"bytes"
	"testing"

	"github.com/brutella/hap/tlv8"
)

// A List Pairings request, which has no identifier, decodes; the answer
// starts with state M2 and separates the pairings.
func TestListPairings(t *testing.T) {
	d := struct {
		Method     byte   `tlv8:"0"`
		Identifier string `tlv8:"1,optional"`
		PublicKey  []byte `tlv8:"3,optional"`
		Permission byte   `tlv8:"11,optional"`
		State      byte   `tlv8:"6"`
	}{}
	if err := tlv8.Unmarshal([]byte{6, 1, 1, 0, 1, MethodListPairings}, &d); err != nil || d.Method != MethodListPairings {
		t.Fatalf("%v %+v", err, d)
	}
	got := listPairingsResponse([]Pairing{{Name: "a", PublicKey: []byte{1}, Permission: 1}, {Name: "b", PublicKey: []byte{2}}})
	want := []byte{6, 1, 2, 1, 1, 'a', 3, 1, 1, 11, 1, 1, 0xff, 0, 1, 1, 'b', 3, 1, 2, 11, 1, 0}
	if !bytes.Equal(got, want) {
		t.Fatalf("% x", got)
	}
}
