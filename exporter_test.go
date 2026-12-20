package main

import (
	"context"
	"log"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// The real schema is CIG's and not in the repo; tests that need it skip without a local extract.
const testProtoset = "proto/telemetry.protoset"

func realSchema(t *testing.T) *schema {
	t.Helper()
	if _, err := os.Stat(testProtoset); err != nil {
		t.Skip("no " + testProtoset + " (run extract-proto)")
	}
	s, err := loadSchema("", testProtoset)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestExtractDescriptors(t *testing.T) {
	fd := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("sc/game/telemetry/v1/api.proto"),
		Package: proto.String(pkg),
		Syntax:  proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: proto.String("TelemetryStreamRequest")},
			{Name: proto.String("TelemetryStreamResponse"), Field: []*descriptorpb.FieldDescriptorProto{{
				Name: proto.String("x"), Number: proto.Int32(1),
				Type:  descriptorpb.FieldDescriptorProto_TYPE_INT32.Enum(),
				Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			}}},
		},
	}
	b, err := proto.Marshal(fd)
	if err != nil {
		t.Fatal(err)
	}
	// Junk around it, a truncated copy first, and a 0xff after the end so the field walk stops there.
	data := append([]byte("MZ\x00junk sc/game/telemetry/ noise "), b[:len(b)/2]...)
	data = append(data, "\xff\xff padding "...)
	data = append(data, b...)
	data = append(data, "\xff\xfftrailer"...)
	path := t.TempDir() + "/StarCitizen.exe"
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := loadSchema(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.fds.File) != 1 || !proto.Equal(s.fds.File[0], fd) {
		t.Fatalf("got %v", s.fds.File)
	}
	if s.resp.Fields().ByName("x") == nil {
		t.Fatal("response field missing")
	}
}

func TestExtractRealSchema(t *testing.T) {
	s := realSchema(t)
	data := []byte("MZ junk")
	for _, f := range s.fds.File {
		b, err := proto.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		data = append(append(data, b...), "\xff\xff between files "...)
	}
	got, err := extractDescriptors(data)
	if err != nil {
		t.Fatal(err)
	}
	// The extractor sorts files by name, the protoset may not: compare by name.
	want := map[string]*descriptorpb.FileDescriptorProto{}
	for _, f := range s.fds.File {
		want[f.GetName()] = f
	}
	if len(got.File) != len(want) {
		t.Fatalf("got %d files, want %d", len(got.File), len(want))
	}
	for _, f := range got.File {
		if !proto.Equal(f, want[f.GetName()]) {
			t.Errorf("%s differs from the protoset", f.GetName())
		}
	}
}

// Every metric path must exist in the schema, so a typo or a renamed field shows up here.
func TestPathsExistInSchema(t *testing.T) {
	s := realSchema(t)
	check := func(path string) {
		md := s.resp
		parts := strings.Split(path, ".")
		for i, p := range parts {
			fd := md.Fields().ByName(protoreflect.Name(p))
			if fd == nil {
				t.Errorf("%s: no field %q", path, p)
				return
			}
			if i < len(parts)-1 {
				md = fd.Message()
			}
		}
	}
	for _, g := range gauges {
		check(g.path)
	}
	for _, in := range infos {
		check(in.root)
		for _, l := range in.labels {
			check(l[1])
		}
	}
	for _, p := range append(redactPaths, "actor.state.location.hierarchy", "vehicle.state.power", "vehicle.state.annunciators",
		"vehicle.state.shields.faces", "weapons.countermeasures", "weapons.weapons", "events.events",
		"game.debug.server.hitch_count", "vehicle.state.quantum_travel.state") {
		check(p)
	}
}

// walk returns the message holding the last field of path, creating messages on the way.
func walk(t *testing.T, m protoreflect.Message, path string) (protoreflect.Message, protoreflect.FieldDescriptor) {
	t.Helper()
	parts := strings.Split(path, ".")
	for i, p := range parts {
		fd := m.Descriptor().Fields().ByName(protoreflect.Name(p))
		if fd == nil {
			t.Fatalf("%s: no field %s", path, p)
		}
		if i == len(parts)-1 {
			return m, fd
		}
		m = m.Mutable(fd).Message()
	}
	return nil, nil
}

// set sets a scalar field (enums by value name); on a repeated field it appends.
func set(t *testing.T, m protoreflect.Message, path string, v any) {
	t.Helper()
	m, fd := walk(t, m, path)
	if name, ok := v.(string); ok && fd.Kind() == protoreflect.EnumKind {
		ev := fd.Enum().Values().ByName(protoreflect.Name(name))
		if ev == nil {
			t.Fatalf("%s: no enum value %s", path, name)
		}
		v = ev.Number()
	}
	if fd.IsList() {
		m.Mutable(fd).List().Append(protoreflect.ValueOf(v))
		return
	}
	m.Set(fd, protoreflect.ValueOf(v))
}

// add appends a new element to a repeated message field and returns it.
func add(t *testing.T, m protoreflect.Message, path string) protoreflect.Message {
	t.Helper()
	m, fd := walk(t, m, path)
	list := m.Mutable(fd).List()
	el := list.NewElement()
	list.Append(el)
	return el.Message()
}

func TestParsePassphrase(t *testing.T) {
	long := strings.Repeat("x", 129)
	for _, c := range []struct {
		flag, env, want string
		wantErr         bool
	}{
		{"  s3cret pass  ", "", "s3cret pass", false}, // trimmed, inner space kept
		{"", " from-env ", "from-env", false},
		{"flag", "env", "flag", false}, // flag wins
		{"", "", "", false},            // none: sent without header
		{long, "", "", true},
		{long[:128], "", long[:128], false},
		{"tab\there", "", "", true},
		{"grüße", "", "", true},
	} {
		t.Setenv(passphraseEnv, c.env)
		got, err := parsePassphrase(c.flag)
		if got != c.want || (err != nil) != c.wantErr {
			t.Errorf("parsePassphrase(%q) with env %q = %q, %v", c.flag, c.env, got, err)
		}
		if err != nil && strings.Contains(err.Error(), c.flag) {
			t.Errorf("error leaks the passphrase: %v", err)
		}
	}
}

func TestLogFileAppends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "exporter.log")
	if err := os.WriteFile(path, []byte("earlier run\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	// The invalid port makes serve return right after its startup message.
	if err := serve([]string{"-log-file", path, "-listen", "127.0.0.1:-1", "-exe", "missing.exe"}); err == nil {
		t.Fatal("serve accepted an invalid port")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), "earlier run\n") || !strings.Contains(string(got), "listening on") {
		t.Errorf("log file content: %q", got)
	}
}

func TestOddValues(t *testing.T) {
	s := realSchema(t)
	f := dynamicpb.NewMessage(s.resp)
	set(t, f, "vehicle.state.quantum_travel.state", "QUANTUM_TRAVEL_STATE_TRAVELING")
	set(t, f, "vehicle.state.quantum_travel.remaining_distance_m", float64(-1))
	for _, n := range []uint32{2, 3} {
		cm := add(t, f, "weapons.countermeasures")
		set(t, cm, "type", "COUNTERMEASURE_TYPE_DECOY")
		set(t, cm, "amount", n)
	}
	reg := prometheus.NewRegistry()
	newExporter("", "", nil, reg).handle(f, time.Now())
	for name, want := range map[string]float64{
		"sc_quantum_jumps_total":           1,
		"sc_quantum_distance_meters_total": 0,
		"sc_weapons_countermeasures":       5,
	} {
		if got := metric(t, reg, name, nil); got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
}

// A patch may change field types; the exporter must skip such fields instead of panicking.
func TestSchemaDrift(t *testing.T) {
	s := realSchema(t)
	fds := proto.Clone(s.fds).(*descriptorpb.FileDescriptorSet)
	fdp := func(msg, name string) *descriptorpb.FieldDescriptorProto {
		for _, f := range fds.File {
			for _, m := range f.MessageType {
				for _, fd := range m.Field {
					if m.GetName() == msg && fd.GetName() == name {
						return fd
					}
				}
			}
		}
		t.Fatalf("no field %s.%s", msg, name)
		return nil
	}
	for _, f := range []*descriptorpb.FieldDescriptorProto{fdp("ServerPerformance", "hitch_count"), fdp("VehicleQuantumTravel", "remaining_distance_m"),
		fdp("VehicleShields", "faces"), fdp("WeaponState", "is_powered")} {
		f.Type, f.TypeName = descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(), nil
	}
	for _, f := range []*descriptorpb.FieldDescriptorProto{fdp("EventsFrame", "events"), fdp("ActorLocation", "hierarchy"), fdp("WeaponsFrame", "countermeasures")} {
		f.Label = descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()
	}
	fdp("VehicleAnnunciator", "pwr").Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
	b, err := proto.Marshal(fds)
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/drift.protoset"
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	ds, err := loadSchema("", path)
	if err != nil {
		t.Fatal(err)
	}

	f := dynamicpb.NewMessage(ds.resp)
	set(t, f, "game.debug.server.hitch_count", "7")
	set(t, f, "events.events.type", "GAME_EVENT_TYPE_ACTOR_DEAD")
	set(t, f, "actor.state.location.hierarchy.display_name", "Stanton")
	set(t, f, "vehicle.state.quantum_travel.state", "QUANTUM_TRAVEL_STATE_TRAVELING")
	set(t, f, "vehicle.state.quantum_travel.remaining_distance_m", "far")
	set(t, f, "vehicle.state.shields.faces", "front")
	set(t, f, "vehicle.state.annunciators.pwr", "ANNUNCIATOR_STATE_MAJOR_ON")
	set(t, f, "weapons.countermeasures.type", "COUNTERMEASURE_TYPE_DECOY")
	set(t, add(t, f, "weapons.weapons"), "is_powered", "yes")

	reg := prometheus.NewRegistry()
	newExporter("", "", nil, reg).handle(f, time.Now())
	for name, want := range map[string]float64{
		"sc_quantum_jumps_total":           1,  // unchanged field still works
		"sc_quantum_distance_meters_total": 0,  // now a string: skipped
		"sc_server_hitches_total":          0,  // hitch_count now a string: skipped
		"sc_weapons":                       1,  // still a list
		"sc_weapons_powered":               0,  // is_powered now a string: skipped
		"sc_actor_events_total":            -1, // events no longer a list: not counted
		"sc_vehicle_shield_face_ratio":     -1,
		"sc_weapons_countermeasures":       -1,
	} {
		if got := metric(t, reg, name, nil); got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
}

func TestStreamToMetrics(t *testing.T) {
	s := realSchema(t)
	frame := dynamicpb.NewMessage(s.resp)
	set(t, frame, "game.state", "GAME_STATE_IN_GAME")
	set(t, frame, "game.debug.frame_time_ms", float32(20))
	set(t, frame, "game.debug.server.hitch_count", uint32(2))
	set(t, frame, "actor.state.locomotion", "ACTOR_LOCOMOTION_STATE_SEATED")
	set(t, frame, "actor.state.uec_balance", int64(12345))
	set(t, frame, "vehicle.state.class_name", "TEST_Ship")
	set(t, frame, "vehicle.state.power.engines", true)
	set(t, frame, "vehicle.state.flight.instruments.atmospheric_density", float32(1.25))
	for _, f := range []float32{1, 0.5, 0.25, 0} {
		set(t, frame, "vehicle.state.shields.faces", f)
	}
	set(t, frame, "vehicle.state.quantum_travel.state", "QUANTUM_TRAVEL_STATE_TRAVELING")
	set(t, frame, "vehicle.state.quantum_travel.remaining_distance_m", float64(1000))
	set(t, add(t, frame, "events.events"), "type", "GAME_EVENT_TYPE_ACTOR_DEAD")

	const n = 3
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, st grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(st)
		if method != streamMethod {
			t.Errorf("unexpected RPC %s", method)
		}
		// Like the game: the passphrase as a bearer token, else UNAUTHENTICATED.
		md, _ := metadata.FromIncomingContext(st.Context())
		if got := md.Get("authorization"); len(got) != 1 || got[0] != "Bearer s3cret pass" {
			t.Errorf("authorization = %q", got)
			return status.Error(codes.Unauthenticated, "passphrase missing or wrong")
		}
		if err := st.RecvMsg(dynamicpb.NewMessage(s.req)); err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			if err := st.SendMsg(frame); err != nil {
				return err
			}
			time.Sleep(50 * time.Millisecond)
		}
		<-st.Context().Done() // hold the stream open, like the game
		return nil
	}))
	go srv.Serve(lis)
	defer srv.Stop()

	reg := prometheus.NewRegistry()
	e := newExporter(lis.Addr().String(), "s3cret pass", func() (*schema, error) { return s, nil }, reg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.run(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for metric(t, reg, "sc_telemetry_frames_total", nil) < n {
		if time.Now().After(deadline) {
			t.Fatal("timeout waiting for frames")
		}
		time.Sleep(20 * time.Millisecond)
	}

	for _, c := range []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{"sc_telemetry_up", nil, 1},
		{"sc_client_frame_time_seconds", nil, 0.02},
		{"sc_actor_uec_balance", nil, 12345},
		{"sc_actor_events_total", map[string]string{"type": "actor_dead"}, n},
		{"sc_vehicle_power_on", map[string]string{"subsystem": "engines"}, 1},
		{"sc_vehicle_power_on", map[string]string{"subsystem": "powerplants"}, 0},
		{"sc_vehicle_info", map[string]string{"class": "TEST_Ship"}, 1},
		{"sc_quantum_jumps_total", nil, 1},
		{"sc_quantum_distance_meters_total", nil, 1000},
		{"sc_server_hitches_total", nil, 2}, // identical frames repeat one server report: counted once
		{"sc_vehicle_atmospheric_density_grams_per_cubic_meter", nil, 1250},
		{"sc_vehicle_shield_face_ratio", map[string]string{"face": "left"}, 0.25},
		{"sc_vehicle_shield_face_ratio", map[string]string{"face": "back"}, 0.5},
	} {
		if got := metric(t, reg, c.name, c.labels); math.Abs(got-c.want) > 1e-6 {
			t.Errorf("%s%v = %v, want %v", c.name, c.labels, got, c.want)
		}
	}
	for _, name := range []string{"sc_game_state_seconds_total", "sc_vehicle_seconds_total", "sc_quantum_travel_seconds_total"} {
		if got := metric(t, reg, name, nil); got < 0.05 || got > 1 {
			t.Errorf("%s = %v, want about 0.1", name, got)
		}
	}
}

// metric returns the value of the first series of name whose labels include labels; -1 if absent.
func metric(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	series:
		for _, m := range mf.Metric {
			have := map[string]string{}
			for _, lp := range m.Label {
				have[lp.GetName()] = lp.GetValue()
			}
			for k, v := range labels {
				if have[k] != v {
					continue series
				}
			}
			switch {
			case m.Gauge != nil:
				return m.Gauge.GetValue()
			case m.Counter != nil:
				return m.Counter.GetValue()
			}
		}
	}
	return -1
}

func TestShieldFace(t *testing.T) {
	for _, c := range []struct {
		i, n int
		want string
	}{{0, 1, "bubble"}, {1, 2, "back"}, {3, 4, "right"}, {2, 3, "2"}} {
		if got := shieldFace(c.i, c.n); got != c.want {
			t.Errorf("shieldFace(%d, %d) = %q, want %q", c.i, c.n, got, c.want)
		}
	}
}

func TestServerHitches(t *testing.T) {
	s := realSchema(t)
	reg := prometheus.NewRegistry()
	e := newExporter("", "", nil, reg)
	// Each server report repeats in about 20 frames; only a changed report adds its hitches.
	for _, r := range []struct {
		fps     float32
		hitches uint32
	}{{30, 1}, {30, 1}, {30, 1}, {31.5, 0}, {29, 3}, {29, 3}, {30, 1}} {
		f := dynamicpb.NewMessage(s.resp)
		set(t, f, "game.debug.server.fps", r.fps)
		set(t, f, "game.debug.server.hitch_count", r.hitches)
		e.handle(f, time.Now())
	}
	if got := metric(t, reg, "sc_server_hitches_total", nil); got != 5 {
		t.Errorf("sc_server_hitches_total = %v, want 5 (1 + 3 + 1)", got)
	}
}

// As in the Paladin capture: radar altitude is FLT_MAX in space, and the vehicle sub-frame is gone in the first frame on foot.
func TestSnapshotAndSentinel(t *testing.T) {
	s := realSchema(t)
	reg := prometheus.NewRegistry()
	e := newExporter("", "", nil, reg)
	seated := dynamicpb.NewMessage(s.resp)
	set(t, seated, "vehicle.state.class_name", "ANVL_Paladin")
	set(t, seated, "vehicle.state.flight.instruments.altitude", float32(63838.5))
	set(t, seated, "vehicle.state.flight.instruments.radar_altitude", float32(math.MaxFloat32))
	e.handle(seated, time.Now())
	if got := metric(t, reg, "sc_vehicle_altitude_meters", nil); got != 63838.5 {
		t.Errorf("altitude = %v", got)
	}
	if got := metric(t, reg, "sc_vehicle_radar_altitude_meters", nil); got != -1 {
		t.Errorf("radar altitude sentinel exported as %v", got)
	}
	onFoot := dynamicpb.NewMessage(s.resp)
	set(t, onFoot, "actor.state.locomotion", "ACTOR_LOCOMOTION_STATE_ON_FOOT")
	e.handle(onFoot, time.Now())
	if got := metric(t, reg, "sc_vehicle_info", nil); got != -1 {
		t.Error("vehicle still exported after leaving the seat")
	}
}

func TestStaleFrameNotExported(t *testing.T) {
	s := realSchema(t)
	reg := prometheus.NewRegistry()
	e := newExporter("", "", nil, reg)
	f := dynamicpb.NewMessage(s.resp)
	set(t, f, "vehicle.state.class_name", "ANVL_Paladin")
	e.handle(f, time.Now().Add(-staleAfter-time.Second))
	if got := metric(t, reg, "sc_telemetry_up", nil); got != 0 {
		t.Errorf("sc_telemetry_up = %v, want 0", got)
	}
	if got := metric(t, reg, "sc_vehicle_info", nil); got != -1 {
		t.Error("vehicle from a stale frame exported")
	}
}
