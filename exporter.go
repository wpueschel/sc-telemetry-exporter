package main

import (
	"context"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	// Without a frame for this long, nothing is exported (stream stalled or game gone).
	staleAfter = 5 * time.Second
	// Gaps between frames longer than this are not counted as play time (stall, reconnect).
	// Captures show normal gaps of 50 ms and occasional ones up to 1.6 s.
	maxFrameGap = staleAfter
	maxBackoff  = 30 * time.Second
)

type exporter struct {
	target     string
	passphrase string

	mu         sync.Mutex
	sub        map[string]protoreflect.Message // sub-frames of the last frame: game, actor, vehicle, ...
	lastFrame  time.Time
	traveling  bool
	lastServer protoreflect.Message // last game server report, to count each report's hitches once

	frames, reconnects, hitches          prometheus.Counter
	quantumSeconds, quantumJumps, qtDist prometheus.Counter
	events                               *prometheus.CounterVec
	stateSeconds, ingameSeconds          *prometheus.CounterVec
	operatorSeconds, vehicleSeconds      *prometheus.CounterVec
}

func newExporter(target, passphrase string, reg prometheus.Registerer) *exporter {
	f := promauto.With(reg)
	e := &exporter{
		target:     target,
		passphrase: passphrase,
		sub:        map[string]protoreflect.Message{},

		frames:     f.NewCounter(prometheus.CounterOpts{Name: "sc_telemetry_frames_total", Help: "Telemetry frames received."}),
		reconnects: f.NewCounter(prometheus.CounterOpts{Name: "sc_telemetry_reconnects_total", Help: "Stream (re)connect attempts after the first."}),
		hitches:    f.NewCounter(prometheus.CounterOpts{Name: "sc_server_hitches_total", Help: "Game server frames longer than the maximum time step, summed over server reports."}),

		quantumSeconds: f.NewCounter(prometheus.CounterOpts{Name: "sc_quantum_travel_seconds_total", Help: "Time spent in quantum travel."}),
		quantumJumps:   f.NewCounter(prometheus.CounterOpts{Name: "sc_quantum_jumps_total", Help: "Quantum jumps started."}),
		qtDist:         f.NewCounter(prometheus.CounterOpts{Name: "sc_quantum_distance_meters_total", Help: "Quantum travel distance, from the remaining distance at jump start."}),

		events:          f.NewCounterVec(prometheus.CounterOpts{Name: "sc_actor_events_total", Help: "Actor events (spawn, dead, downed, ...)."}, []string{"type"}),
		stateSeconds:    f.NewCounterVec(prometheus.CounterOpts{Name: "sc_game_state_seconds_total", Help: "Time per game state while telemetry flows."}, []string{"state"}),
		ingameSeconds:   f.NewCounterVec(prometheus.CounterOpts{Name: "sc_ingame_seconds_total", Help: "Time with an actor, by locomotion and crew role."}, []string{"locomotion", "crew_role"}),
		operatorSeconds: f.NewCounterVec(prometheus.CounterOpts{Name: "sc_operator_mode_seconds_total", Help: "Time per operator mode (flight, mining, salvage, ...)."}, []string{"mode"}),
		vehicleSeconds:  f.NewCounterVec(prometheus.CounterOpts{Name: "sc_vehicle_seconds_total", Help: "Time per vehicle class."}, []string{"vehicle_class"}),
	}
	f.NewGauge(prometheus.GaugeOpts{
		Name: "sc_telemetry_exporter_build_info", Help: "Exporter version (value 1).", ConstLabels: prometheus.Labels{"version": version},
	}).Set(1)
	reg.MustRegister(e)
	return e
}

// run holds the stream open and reconnects with exponential backoff until ctx ends.
func (e *exporter) run(ctx context.Context) {
	backoff := time.Second
	for first := true; ctx.Err() == nil; first = false {
		if !first {
			e.reconnects.Inc()
		}
		n, err := e.streamOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		logf("stream ended after %d frames: %v%s (retry in %s)", n, err, streamHint(err), backoff)
		if n > 0 {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if n == 0 {
			backoff = min(2*backoff, maxBackoff)
		}
	}
}

func (e *exporter) streamOnce(ctx context.Context) (int, error) {
	st, closeConn, err := openStream(ctx, e.target, e.passphrase)
	if err != nil {
		return 0, err
	}
	defer closeConn()
	for n := 0; ; n++ {
		m, err := recvFrame(st)
		if errors.Is(err, io.EOF) {
			return n, errors.New("server closed the stream")
		}
		if err != nil {
			return n, err
		}
		if n == 0 {
			logf("receiving telemetry from %s", e.target)
		}
		e.handle(m, time.Now())
	}
}

// handle stores the frame's sub-frames and updates the counters.
func (e *exporter) handle(m protoreflect.Message, now time.Time) {
	e.frames.Inc()
	e.mu.Lock()
	defer e.mu.Unlock()

	// hitch_count covers one server report (about a second) and repeats in every frame until the next
	// report, so a scraped gauge would miss most hitches. Add it once per report: the server's float
	// stats make consecutive reports differ, an unchanged message is the same report.
	if v, fd, ok := field(m, "game.debug.server"); ok && fd.Message() != nil && !fd.IsList() {
		if srv := v.Message(); e.lastServer == nil || !proto.Equal(e.lastServer.Interface(), srv.Interface()) {
			if n, ok := fieldNum(srv, "hitch_count"); ok && n > 0 && !math.IsInf(n, 0) {
				e.hitches.Add(n)
			}
			e.lastServer = srv
		}
	}
	// Each frame is a full snapshot (seen in 5.0.205 captures): a sub-frame missing from it, e.g. the
	// vehicle right after leaving the seat, is gone now, not after staleAfter.
	clear(e.sub)
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Message() != nil && !fd.IsList() && !fd.IsMap() && fd.Name() != "events" {
			e.sub[string(fd.Name())] = v.Message()
		}
		return true
	})
	if list, ok := msgList(field(m, "events.events")); ok {
		for i := 0; i < list.Len(); i++ {
			if tv, tfd, ok := field(list.Get(i).Message(), "type"); ok {
				e.events.WithLabelValues(label(tv, tfd)).Inc()
			}
		}
	}

	// Quantum jump detection runs on every frame, play time only for frames close enough together.
	traveling := e.str("vehicle.state.quantum_travel.state") == "traveling"
	if traveling && !e.traveling {
		e.quantumJumps.Inc()
		// Counter.Add panics on negative values (e.g. -1 for unknown); NaN and Inf would poison the counter.
		if d, ok := e.num("vehicle.state.quantum_travel.remaining_distance_m"); ok && d > 0 && !math.IsInf(d, 0) {
			e.qtDist.Add(d)
		}
	}
	e.traveling = traveling

	dt := now.Sub(e.lastFrame)
	e.lastFrame = now
	if dt <= 0 || dt > maxFrameGap {
		return
	}
	sec := dt.Seconds()
	if s := e.str("game.state"); s != "" {
		e.stateSeconds.WithLabelValues(s).Add(sec)
	}
	if _, ok := e.get("actor.state"); ok {
		e.ingameSeconds.WithLabelValues(e.str("actor.state.locomotion"), e.str("actor.state.crew_role")).Add(sec)
	}
	if s := e.str("actor.state.operator_mode"); s != "" {
		e.operatorSeconds.WithLabelValues(s).Add(sec)
	}
	if s := e.str("vehicle.state.class_name"); s != "" {
		e.vehicleSeconds.WithLabelValues(s).Add(sec)
	}
	if traveling {
		e.quantumSeconds.Add(sec)
	}
}

// get looks up a path whose first element is a sub-frame name. Caller holds mu.
func (e *exporter) get(path string) (protoreflect.Value, bool) {
	v, _, ok := e.getField(path)
	return v, ok
}

func (e *exporter) getField(path string) (protoreflect.Value, protoreflect.FieldDescriptor, bool) {
	name, rest, _ := strings.Cut(path, ".")
	msg, ok := e.sub[name]
	if !ok {
		return protoreflect.Value{}, nil, false
	}
	if rest == "" {
		return protoreflect.ValueOfMessage(msg), nil, true
	}
	return field(msg, rest)
}

func (e *exporter) num(path string) (float64, bool) {
	v, fd, ok := e.getField(path)
	if !ok || fd == nil {
		return 0, false
	}
	return number(v, fd)
}

func (e *exporter) str(path string) string {
	v, fd, ok := e.getField(path)
	if !ok || fd == nil || fd.Message() != nil || fd.IsList() {
		return ""
	}
	return label(v, fd)
}

// Gauges: metric name, help, field path, scale factor (to base units).
// Units from the official API reference (developers.robertsspaceindustries.com/sc/sdk/5.0.0/api). Prometheus base
// units where they exist (seconds, bytes, meters, celsius, grams, ratio); otherwise the game unit as suffix.
// Values without a documented unit carry no suffix.
var gauges = []struct {
	name, help, path string
	scale            float64
}{
	{"sc_client_fps", "Client frames per second.", "game.debug.fps", 1},
	{"sc_client_frame_time_seconds", "Client frame time.", "game.debug.frame_time_ms", 1e-3},
	{"sc_client_main_thread_seconds", "Client main thread time per frame.", "game.debug.main_thread_ms", 1e-3},
	{"sc_client_render_thread_seconds", "Client render thread time per frame.", "game.debug.render_thread_ms", 1e-3},
	{"sc_client_gpu_seconds", "GPU time per frame.", "game.debug.gpu_ms", 1e-3},
	{"sc_client_vram_used_bytes", "Dedicated video memory in use, including memory demoted to system memory.", "game.debug.vram.used_mb", 1 << 20},
	{"sc_client_vram_budget_bytes", "Video memory budget reported by the driver.", "game.debug.vram.budget_mb", 1 << 20},
	{"sc_network_ping_seconds", "Round-trip time of the last ping to the game server.", "game.debug.network.ping_ms", 1e-3},
	{"sc_network_packet_loss_ratio", "Lost sent packets over the recent window.", "game.debug.network.packet_loss_percent", 0.01},
	{"sc_network_receive_bytes_per_second", "Network receive rate.", "game.debug.network.bits_per_second_in", 1.0 / 8},
	{"sc_network_transmit_bytes_per_second", "Network transmit rate.", "game.debug.network.bits_per_second_out", 1.0 / 8},
	{"sc_server_fps", "Game server frames per second.", "game.debug.server.fps", 1},
	{"sc_server_frame_time_min_seconds", "Game server minimum frame time.", "game.debug.server.min_frame_time_ms", 1e-3},
	{"sc_server_frame_time_max_seconds", "Game server maximum frame time.", "game.debug.server.max_frame_time_ms", 1e-3},
	{"sc_game_menu_open", "1 if a menu is open.", "game.menu_open", 1},

	{"sc_actor_health", "Actor health.", "actor.vitals.health.current", 1},
	{"sc_actor_health_max", "Actor maximum health.", "actor.vitals.health.max", 1},
	{"sc_actor_oxygen", "Actor oxygen.", "actor.vitals.oxygen.current", 1},
	{"sc_actor_oxygen_max", "Actor maximum oxygen.", "actor.vitals.oxygen.max", 1},
	{"sc_actor_hunger", "Actor hunger.", "actor.vitals.hunger.current", 1},
	{"sc_actor_hunger_max", "Actor maximum hunger.", "actor.vitals.hunger.max", 1},
	{"sc_actor_thirst", "Actor thirst.", "actor.vitals.thirst.current", 1},
	{"sc_actor_thirst_max", "Actor maximum thirst.", "actor.vitals.thirst.max", 1},
	{"sc_actor_body_temperature_celsius", "Core body temperature.", "actor.vitals.body_temperature.current", 1},
	{"sc_actor_body_temperature_max_celsius", "Maximum core body temperature.", "actor.vitals.body_temperature.max", 1},
	{"sc_actor_heart_rate_beats_per_minute", "Actor heart rate.", "actor.vitals.heart_rate", 1},
	{"sc_actor_gravity_g", "Local gravitational acceleration (1 = Earth standard gravity).", "actor.vitals.gravity", 1},
	{"sc_actor_pressure_atmospheres", "Atmospheric pressure around the actor.", "actor.vitals.pressure", 1},
	{"sc_actor_intoxication_level", "Intoxication: 0 sober, 1 mild, 2 intoxicated, 3 overdosed.", "actor.vitals.intoxication_level", 1},
	{"sc_actor_uec_balance", "aUEC balance.", "actor.state.uec_balance", 1},
	{"sc_actor_crimestat", "CrimeStat level.", "actor.state.crime_stat", 1},
	{"sc_actor_armistice_zone", "1 inside an armistice zone.", "actor.state.location.armistice_zone", 1},
	{"sc_actor_contract_objectives_completed", "Objectives completed in the tracked contract.", "actor.state.tracked_contract.details.objectives_completed", 1},
	{"sc_actor_contract_objectives_total", "Objectives in the tracked contract.", "actor.state.tracked_contract.details.objectives_total", 1},
	{"sc_actor_external_temperature_celsius", "Apparent temperature outside the suit.", "actor.environment.external_temperature", 1},
	{"sc_actor_radiation_rate", "Ambient radiation rate.", "actor.environment.ambient_radiation_rate", 1},
	{"sc_actor_breathable_atmosphere", "1 if the atmosphere is breathable.", "actor.environment.breathable_atmosphere", 1},

	{"sc_vehicle_health_ratio", "Overall vehicle health (1 = undamaged).", "vehicle.state.health", 1},
	{"sc_vehicle_shield_level_ratio", "Overall shield level.", "vehicle.state.shields.level", 1},
	{"sc_vehicle_lights_on", "1 if vehicle lights are on.", "vehicle.state.lights_enabled", 1},
	{"sc_vehicle_master_mode_spooled", "1 if the master mode is spooled.", "vehicle.state.master_mode.spooled", 1},
	{"sc_vehicle_landed", "1 if landed.", "vehicle.state.flight.state.is_landed", 1},
	{"sc_vehicle_speed_meters_per_second", "Vehicle speed.", "vehicle.state.flight.instruments.speed", 1},
	{"sc_vehicle_hydrogen_fuel_ratio", "Hydrogen fuel level (1 = full).", "vehicle.state.flight.instruments.hydrogen_fuel", 1},
	{"sc_vehicle_quantum_fuel_ratio", "Quantum fuel level (1 = full).", "vehicle.state.flight.instruments.quantum_fuel", 1},
	{"sc_vehicle_g", "Current g-load.", "vehicle.state.flight.instruments.g_meter.current", 1},
	{"sc_vehicle_g_max", "Peak g-load held by the game's g-meter (rises during a flight; reset not yet observed).", "vehicle.state.flight.instruments.g_meter.max", 1},
	{"sc_vehicle_boost_reserves_ratio", "Remaining boost fuel reserves.", "vehicle.state.flight.instruments.boost.reserves", 1},
	{"sc_vehicle_altitude_meters", "Altitude above sea level, only near a planet.", "vehicle.state.flight.instruments.altitude", 1},
	{"sc_vehicle_radar_altitude_meters", "Altitude above the terrain below.", "vehicle.state.flight.instruments.radar_altitude", 1},
	{"sc_vehicle_vertical_speed_meters_per_second", "Rate of climb or descent.", "vehicle.state.flight.instruments.vertical_speed_indicator", 1},
	{"sc_vehicle_atmospheric_density_grams_per_cubic_meter", "Atmospheric density at the vehicle.", "vehicle.state.flight.instruments.atmospheric_density", 1000},
	{"sc_vehicle_heading_degrees", "Compass heading (0-360).", "vehicle.state.flight.instruments.heading", 1},
	{"sc_vehicle_quantum_spool_ratio", "Quantum drive spool progress.", "vehicle.state.quantum_travel.spool_ratio", 1},
	{"sc_vehicle_quantum_calibration_ratio", "Quantum drive calibration progress toward the target.", "vehicle.state.quantum_travel.calibration_ratio", 1},
	{"sc_vehicle_quantum_eta_seconds", "Time until the planned quantum arrival, only while traveling.", "vehicle.state.quantum_travel.eta_seconds", 1},
	{"sc_vehicle_quantum_remaining_distance_meters", "Distance left to the planned quantum arrival, only while traveling.", "vehicle.state.quantum_travel.remaining_distance_m", 1},

	{"sc_weapons_preset_index", "Selected weapons preset.", "weapons.preset_index", 1},
}

// Info metrics (value 1): exported while the root message is present.
var infos = []struct {
	name, help, root string
	labels           [][2]string // label name, field path
}{
	{"sc_game_info", "Game state, mode and shard.", "game", [][2]string{
		{"state", "game.state"}, {"game_mode", "game.game_mode"}, {"shard_name", "game.debug.shard_name"}}},
	{"sc_actor_info", "Actor locomotion, crew role, operator mode and jurisdiction.", "actor.state", [][2]string{
		{"locomotion", "actor.state.locomotion"}, {"crew_role", "actor.state.crew_role"},
		{"operator_mode", "actor.state.operator_mode"}, {"jurisdiction", "actor.state.location.jurisdiction.display_name"}}},
	{"sc_vehicle_info", "Current vehicle.", "vehicle.state", [][2]string{
		{"name", "vehicle.state.name"}, {"class", "vehicle.state.class_name"}, {"manufacturer", "vehicle.state.manufacturer"},
		{"type", "vehicle.state.type"}, {"master_mode", "vehicle.state.master_mode.mode"}}},
	{"sc_vehicle_quantum_info", "Quantum travel state and destination.", "vehicle.state.quantum_travel", [][2]string{
		{"state", "vehicle.state.quantum_travel.state"}, {"destination", "vehicle.state.quantum_travel.destination.display_name"}}},
	{"sc_weapons_preset_info", "Selected weapons preset.", "weapons", [][2]string{{"preset", "weapons.preset_name"}}},
}

// Describe sends nothing: the metric set follows the game's schema, so this is an unchecked collector.
func (e *exporter) Describe(chan<- *prometheus.Desc) {}

func (e *exporter) Collect(ch chan<- prometheus.Metric) {
	e.mu.Lock()
	defer e.mu.Unlock()

	gauge := func(name, help string, v float64, labels ...string) {
		var keys, vals []string
		for i := 0; i+1 < len(labels); i += 2 {
			keys, vals = append(keys, labels[i]), append(vals, labels[i+1])
		}
		ch <- prometheus.MustNewConstMetric(prometheus.NewDesc(name, help, keys, nil), prometheus.GaugeValue, v, vals...)
	}

	up := 0.0
	if !e.lastFrame.IsZero() {
		if time.Since(e.lastFrame) <= staleAfter {
			up = 1
		}
		gauge("sc_telemetry_last_frame_timestamp_seconds", "Time of the last received frame.", float64(e.lastFrame.UnixNano())/1e9)
	}
	gauge("sc_telemetry_up", "1 if telemetry frames arrived in the last 5 seconds.", up)
	if up == 0 {
		return // the last frame's game state is too old to report
	}

	for _, g := range gauges {
		// The game sends the float32 maximum for "no reading", e.g. radar altitude in space; NaN and Inf fail this too.
		if v, ok := e.num(g.path); ok && math.Abs(v) < math.MaxFloat32 {
			gauge(g.name, g.help, v*g.scale)
		}
	}
	for _, in := range infos {
		if _, ok := e.get(in.root); !ok {
			continue
		}
		var labels []string
		for _, l := range in.labels {
			labels = append(labels, l[0], e.str(l[1]))
		}
		gauge(in.name, in.help, 1, labels...)
	}

	if list, ok := msgList(e.getField("actor.state.location.hierarchy")); ok {
		var names []string
		for i := 0; i < list.Len(); i++ {
			if n, nfd, ok := field(list.Get(i).Message(), "display_name"); ok {
				names = append(names, label(n, nfd))
			}
		}
		// shortcut: whole hierarchy in one label; split into system/planet/place once a capture shows its depth.
		gauge("sc_actor_location_info", "Actor location hierarchy, outermost first.", 1, "location", strings.Join(names, " / "))
	}
	// Per-subsystem fields are iterated, so new fields from an SDK update show up without code changes.
	e.eachField("vehicle.state.power", func(fd protoreflect.FieldDescriptor, v protoreflect.Value) {
		if f, ok := number(v, fd); ok {
			gauge("sc_vehicle_power_on", "1 if the subsystem is powered.", f, "subsystem", string(fd.Name()))
		}
	})
	e.eachField("vehicle.state.annunciators", func(fd protoreflect.FieldDescriptor, v protoreflect.Value) {
		if fd.Kind() == protoreflect.EnumKind && !fd.IsList() {
			gauge("sc_vehicle_annunciator", "Annunciator light state (value 1).", 1, "light", string(fd.Name()), "state", label(v, fd))
		}
	})
	if v, fd, ok := e.getField("vehicle.state.shields.faces"); ok && fd != nil && fd.IsList() {
		list := v.List()
		for i := 0; i < list.Len(); i++ {
			if f, ok := scalar(list.Get(i), fd.Kind()); ok {
				gauge("sc_vehicle_shield_face_ratio", "Shield health per face, relative to the max with all generators active.", f, "face", shieldFace(i, list.Len()))
			}
		}
	}
	if list, ok := msgList(e.getField("weapons.countermeasures")); ok {
		// Summed per type: two launchers of one type would otherwise be a duplicate series and fail the scrape.
		amounts := map[string]float64{}
		for i := 0; i < list.Len(); i++ {
			cm := list.Get(i).Message()
			t, tfd, ok := field(cm, "type")
			if a, aok := fieldNum(cm, "amount"); ok && aok {
				amounts[label(t, tfd)] += a
			}
		}
		for t, a := range amounts {
			gauge("sc_weapons_countermeasures", "Countermeasures left.", a, "type", t)
		}
	}
	if list, ok := msgList(e.getField("weapons.weapons")); ok {
		var powered, ready float64
		for i := 0; i < list.Len(); i++ {
			w := list.Get(i).Message()
			if f, ok := fieldNum(w, "is_powered"); ok && f != 0 {
				powered++
			}
			if f, ok := fieldNum(w, "ready_to_fire"); ok && f != 0 {
				ready++
			}
		}
		gauge("sc_weapons", "Weapons in the current vehicle.", float64(list.Len()))
		gauge("sc_weapons_powered", "Powered weapons.", powered)
		gauge("sc_weapons_ready", "Weapons ready to fire.", ready)
	}
}

// shieldFace names face i of n: the API sends 1 (bubble), 2 (front/back) or 4 faces in the order front, back, left, right.
func shieldFace(i, n int) string {
	if n == 1 {
		return "bubble"
	}
	if n == 2 || n == 4 {
		return []string{"front", "back", "left", "right"}[i]
	}
	return strconv.Itoa(i) // undocumented layout
}

func (e *exporter) eachField(path string, fn func(protoreflect.FieldDescriptor, protoreflect.Value)) {
	v, fd, ok := e.getField(path)
	if !ok || fd == nil || fd.Message() == nil || fd.IsList() {
		return
	}
	// Not Range: it skips proto3 fields at their zero value, e.g. a subsystem that is powered off.
	msg := v.Message()
	fields := msg.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		fn(fields.Get(i), msg.Get(fields.Get(i)))
	}
}
