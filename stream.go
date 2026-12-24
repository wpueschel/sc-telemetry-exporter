package main

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/wpueschel/sc-telemetry-exporter/third_party/starcitizen-sdk/telemetryv1"
)

const (
	passphraseEnv = "SC_TELEMETRY_PASSPHRASE"
	streamMethod  = "/sc.game.telemetry.v1.GameTelemetryService/TelemetryStream"
)

// parsePassphrase takes the flag value, else the environment variable, and applies the game's
// rules: up to 128 printable ASCII characters, no surrounding spaces. Errors never contain the value.
func parsePassphrase(flagValue string) (string, error) {
	p := flagValue
	if p == "" {
		p = os.Getenv(passphraseEnv)
	}
	p = strings.TrimSpace(p)
	if len(p) > 128 {
		return "", errors.New("passphrase is longer than 128 characters")
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] > 0x7e {
			return "", errors.New("passphrase must be printable ASCII")
		}
	}
	return p, nil
}

// streamHint explains the game's documented error codes.
func streamHint(err error) string {
	switch status.Code(err) {
	case codes.Unauthenticated:
		return " (set -passphrase or " + passphraseEnv +
			" to the Game Telemetry Passphrase from Options > Comms, FOIP, VR & Head Tracking)"
	case codes.ResourceExhausted:
		return " (the game blocks all calls for about a second after several wrong passphrases)"
	case codes.Unavailable:
		return " (is the game running with Game Telemetry enabled?)"
	}
	return ""
}

// openStream starts TelemetryStream. It is the only RPC this tool ever calls; TriggerGameAction sends input to the game.
func openStream(ctx context.Context, target, passphrase string) (grpc.ClientStream, func(), error) {
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, nil, err
	}
	// The game expects the passphrase as a bearer token on every call; the connection itself is plaintext.
	if passphrase != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+passphrase)
	}
	st, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, streamMethod)
	if err == nil {
		err = st.SendMsg(&telemetryv1.TelemetryStreamRequest{})
	}
	if err == nil {
		err = st.CloseSend()
	}
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return st, func() { conn.Close() }, nil
}

func recvFrame(st grpc.ClientStream) (protoreflect.Message, error) {
	m := &telemetryv1.TelemetryStreamResponse{}
	return m.ProtoReflect(), st.RecvMsg(m)
}

// field walks a dotted path below msg. ok is false if a message on the way, or an
// optional field at the end, is not set, or if the schema has no such field.
func field(msg protoreflect.Message, path string) (protoreflect.Value, protoreflect.FieldDescriptor, bool) {
	parts := strings.Split(path, ".")
	for i, p := range parts {
		fd := msg.Descriptor().Fields().ByName(protoreflect.Name(p))
		if fd == nil || (fd.HasPresence() && !msg.Has(fd)) {
			return protoreflect.Value{}, nil, false
		}
		if i == len(parts)-1 {
			return msg.Get(fd), fd, true
		}
		if fd.Message() == nil || fd.IsList() || fd.IsMap() {
			return protoreflect.Value{}, nil, false
		}
		msg = msg.Get(fd).Message()
	}
	return protoreflect.Value{}, nil, false
}

// Fields are looked up by name from the metric tables: every accessor below checks the field's type
// instead of assuming it, so a field whose type changes in a future SDK schema is skipped, not a panic.

// number converts a scalar field value to float64; ok is false for strings, messages and lists.
func number(v protoreflect.Value, fd protoreflect.FieldDescriptor) (float64, bool) {
	if fd.IsList() || fd.IsMap() {
		return 0, false
	}
	return scalar(v, fd.Kind())
}

// scalar converts a value of a numeric, bool or enum kind, including list elements, to float64.
func scalar(v protoreflect.Value, k protoreflect.Kind) (float64, bool) {
	switch k {
	case protoreflect.BoolKind:
		if v.Bool() {
			return 1, true
		}
		return 0, true
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return v.Float(), true
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return float64(v.Int()), true
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind, protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return float64(v.Uint()), true
	case protoreflect.EnumKind:
		return float64(v.Enum()), true
	}
	return 0, false
}

// fieldNum is field plus number: the numeric value at path below m.
func fieldNum(m protoreflect.Message, path string) (float64, bool) {
	v, fd, ok := field(m, path)
	if !ok {
		return 0, false
	}
	return number(v, fd)
}

// msgList returns a repeated message field, taking field's results directly; false if absent or of another type.
func msgList(v protoreflect.Value, fd protoreflect.FieldDescriptor, ok bool) (protoreflect.List, bool) {
	if !ok || fd == nil || !fd.IsList() || fd.Message() == nil {
		return nil, false
	}
	return v.List(), true
}

// label renders a field value as a label value; enums lose their type prefix: GAME_STATE_IN_GAME -> in_game.
func label(v protoreflect.Value, fd protoreflect.FieldDescriptor) string {
	if fd.IsList() || fd.IsMap() {
		return ""
	}
	switch fd.Kind() {
	case protoreflect.StringKind:
		// proto3 already guarantees UTF-8, but a future SDK schema may change the syntax; invalid label values panic in client_golang.
		return strings.ToValidUTF8(v.String(), "�")
	case protoreflect.EnumKind:
		return enumName(fd.Enum(), v.Enum())
	}
	if f, ok := number(v, fd); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return "" // bytes or message: no sensible label value
}

func enumName(ed protoreflect.EnumDescriptor, n protoreflect.EnumNumber) string {
	ev := ed.Values().ByNumber(n)
	if ev == nil {
		return strconv.Itoa(int(n))
	}
	name := string(ev.Name())
	if u := ed.Values().ByNumber(0); u != nil {
		name = strings.TrimPrefix(name, strings.TrimSuffix(string(u.Name()), "UNSPECIFIED"))
	}
	return strings.ToLower(name)
}
