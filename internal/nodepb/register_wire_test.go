package nodepb

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/proto"
)

func TestRegisterTokenRotationWireField(t *testing.T) {
	field := (&RegisterRequest{}).ProtoReflect().Descriptor().Fields().ByName("rotate_token")
	if field.Number() != 8 {
		t.Fatalf("rotate_token uses field %d, want 8", field.Number())
	}
	for _, tc := range []struct {
		name   string
		wire   []byte
		rotate bool
	}{
		{"pool capability", []byte{0x38, 0x01}, false},
		{"token rotation", []byte{0x40, 0x01}, true},
		{"both capabilities", []byte{0x38, 0x01, 0x40, 0x01}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var request RegisterRequest
			if err := proto.Unmarshal(tc.wire, &request); err != nil {
				t.Fatal(err)
			}
			if request.GetRotateToken() != tc.rotate {
				t.Fatalf("rotate_token = %v, want %v", request.GetRotateToken(), tc.rotate)
			}
		})
	}
	wire, err := proto.Marshal(&RegisterRequest{RotateToken: true})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(wire, []byte{0x40, 0x01}) {
		t.Fatalf("rotation wire = %x, want 4001", wire)
	}
}
