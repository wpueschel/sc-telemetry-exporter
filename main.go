// Command sc-telemetry-exporter exports the Star Citizen local telemetry stream as Prometheus metrics.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

var version = "dev"

const usage = `Usage: sc-telemetry-exporter [command] [flags]

Commands:
  serve          Run the Prometheus exporter (default)
  capture        Record the telemetry stream to a JSONL file
  extract-proto  Write the telemetry schema embedded in StarCitizen.exe
  version        Print the version

Run "sc-telemetry-exporter <command> -h" for the flags of a command.
`

func logf(format string, args ...any) { log.Printf(format, args...) }

func main() {
	cmd, args := "serve", os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(args)
	case "capture":
		err = capture(args)
	case "extract-proto":
		err = extractProto(args)
	case "version":
		fmt.Println(version)
	case "help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		log.Fatal(err)
	}
}

// noArgs rejects positional arguments, which flag parsing would otherwise drop silently.
func noArgs(fs *flag.FlagSet) error {
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q (the game path goes in -exe)", fs.Arg(0))
	}
	return nil
}

// streamFlags returns the target and a function that yields the validated passphrase after fs.Parse.
func streamFlags(fs *flag.FlagSet) (target *string, passphrase func() (string, error)) {
	target = fs.String("target", "127.0.0.1:2942", "telemetry gRPC address of the game")
	// No default shown in -h: the value is a secret. The environment variable keeps it out of the process list.
	p := fs.String("passphrase", "", "Game Telemetry Passphrase from Options > Comms, FOIP, VR & Head Tracking (default $"+passphraseEnv+")")
	return target, func() (string, error) { return parsePassphrase(*p) }
}

func schemaFlags(fs *flag.FlagSet) (exe, protoset *string) {
	exe = fs.String("exe", defaultExe, "path to StarCitizen.exe, source of the telemetry schema")
	protoset = fs.String("protoset", "", "read the schema from this .protoset file instead of StarCitizen.exe")
	return
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	target, passphrase := streamFlags(fs)
	listen := fs.String("listen", ":9842", "address for the /metrics endpoint")
	logFile := fs.String("log-file", "", "append the log to this file instead of writing it to the console")
	exe, protoset := schemaFlags(fs)
	fs.Parse(args)
	if *logFile != "" {
		// shortcut: no rotation, about 1 MB per day while the game is closed; add a size limit if that is too much.
		f, err := os.OpenFile(*logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		log.SetOutput(f) // stays open: main logs the final error after serve returns
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	pass, err := passphrase()
	if err != nil {
		return err
	}
	if pass == "" {
		logf("no passphrase set (-passphrase or %s); game builds that require one will refuse the stream", passphraseEnv)
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	e := newExporter(*target, pass, cachedSchema(*exe, *protoset), reg)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go e.run(ctx)

	mux := http.NewServeMux()
	// ContinueOnError: one inconsistent metric from unexpected game data must not fail the whole scrape.
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError, ErrorLog: log.Default()}))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `sc-telemetry-exporter: <a href="/metrics">/metrics</a>`)
	})
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	logf("sc-telemetry-exporter %s listening on %s, reading telemetry from %s", version, *listen, *target)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Personal fields removed from captures unless -no-redact is given.
var redactPaths = []string{"actor.state.player_name", "actor.state.uec_balance", "actor.state.tracked_contract.details.contract_id"}

func capture(args []string) error {
	fs := flag.NewFlagSet("capture", flag.ExitOnError)
	target, passphrase := streamFlags(fs)
	seconds := fs.Float64("seconds", 300, "capture duration")
	out := fs.String("out", "capture.jsonl", "output file")
	every := fs.Int("every", 1, "keep every Nth frame")
	noRedact := fs.Bool("no-redact", false, "keep player name, aUEC balance and contract ID")
	exe, protoset := schemaFlags(fs)
	fs.Parse(args)
	if err := noArgs(fs); err != nil {
		return err
	}
	if *every < 1 {
		return errors.New("-every must be at least 1")
	}
	pass, err := passphrase()
	if err != nil {
		return err
	}

	s, err := loadSchema(*exe, *protoset)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(*seconds*float64(time.Second)))
	defer cancel()

	st, closeConn, err := openStream(ctx, *target, pass, s)
	if err != nil {
		return fmt.Errorf("%w%s", err, streamHint(err))
	}
	defer closeConn()

	f, err := os.Create(*out)
	if err != nil {
		return err
	}
	defer f.Close() // for early returns; the normal path closes explicitly to see write errors
	w := bufio.NewWriter(f)

	logf("capturing from %s for %.0fs to %s (Ctrl-C stops early)", *target, *seconds, *out)
	start := time.Now()
	frames, kept := 0, 0
	present, events := map[string]int{}, map[string]int{}
	marshal := protojson.MarshalOptions{UseProtoNames: true}
	for {
		m, err := recvFrame(st, s)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, io.EOF) {
				logf("stream error: %v%s", err, streamHint(err))
			}
			break
		}
		frames++
		m.Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
			present[string(fd.Name())]++
			return true
		})
		if list, ok := msgList(field(m, "events.events")); ok {
			for i := 0; i < list.Len(); i++ {
				if t, tfd, ok := field(list.Get(i).Message(), "type"); ok {
					events[label(t, tfd)]++
				}
			}
		}
		if frames%*every != 0 {
			continue
		}
		if !*noRedact {
			for _, p := range redactPaths {
				clearPath(m, p)
			}
		}
		b, err := marshal.Marshal(m)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, `{"t":%.3f,"frame":%s}`+"\n", time.Since(start).Seconds(), b)
		kept++
	}
	// The output often lives on a network share: a failed flush or close means lost frames.
	werr := w.Flush()
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	el := time.Since(start).Seconds()
	logf("frames: %d in %.1fs (%.1f/s), written: %d", frames, el, float64(frames)/max(el, 0.001), kept)
	logf("sub-frames seen: %s", countList(present))
	if len(events) > 0 {
		logf("events: %s", countList(events))
	}
	if werr != nil {
		return fmt.Errorf("writing %s: %w", *out, werr)
	}
	if frames == 0 {
		return errors.New("no frames received")
	}
	return nil
}

func clearPath(m protoreflect.Message, path string) {
	parts := strings.Split(path, ".")
	for i, p := range parts {
		fd := m.Descriptor().Fields().ByName(protoreflect.Name(p))
		if fd == nil || !m.Has(fd) {
			return
		}
		if i == len(parts)-1 {
			m.Clear(fd)
			return
		}
		if fd.Message() == nil || fd.IsList() || fd.IsMap() {
			return
		}
		m = m.Mutable(fd).Message()
	}
}

func countList(c map[string]int) string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, c[k]))
	}
	return strings.Join(parts, ", ")
}

func extractProto(args []string) error {
	fs := flag.NewFlagSet("extract-proto", flag.ExitOnError)
	outDir := fs.String("out", ".", "output directory")
	fs.Parse(args)
	exe := defaultExe
	if fs.NArg() > 0 {
		exe = fs.Arg(0)
	}
	s, err := loadSchema(exe, "")
	if err != nil {
		return err
	}
	bin, err := proto.Marshal(s.fds)
	if err != nil {
		return err
	}
	// The text form is for diffing the schema between game patches.
	txt, err := prototext.MarshalOptions{Multiline: true}.Marshal(s.fds)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return err
	}
	for name, data := range map[string][]byte{"telemetry.protoset": bin, "telemetry.txtpb": txt} {
		if err := os.WriteFile(filepath.Join(*outDir, name), data, 0o644); err != nil {
			return err
		}
	}
	for _, f := range s.fds.File {
		logf("%s: %d messages, %d enums, %d services", f.GetName(), len(f.MessageType), len(f.EnumType), len(f.Service))
	}
	logf("wrote telemetry.protoset and telemetry.txtpb to %s", *outDir)
	return nil
}
