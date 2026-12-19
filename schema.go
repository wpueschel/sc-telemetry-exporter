package main

import (
	"bytes"
	"fmt"
	"os"
	"runtime/debug"
	"sort"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

const (
	pkg          = "sc.game.telemetry.v1"
	streamMethod = "/" + pkg + ".GameTelemetryService/TelemetryStream"
	defaultExe   = `C:\Program Files\Roberts Space Industries\StarCitizen\LIVE\Bin64\StarCitizen.exe`
)

type schema struct {
	fds       *descriptorpb.FileDescriptorSet
	req, resp protoreflect.MessageDescriptor
}

// loadSchema reads the telemetry schema from a .protoset file if given, otherwise from the game executable.
func loadSchema(exe, protoset string) (*schema, error) {
	var fds *descriptorpb.FileDescriptorSet
	if protoset != "" {
		data, err := os.ReadFile(protoset)
		if err != nil {
			return nil, err
		}
		fds = &descriptorpb.FileDescriptorSet{}
		if err := proto.Unmarshal(data, fds); err != nil {
			return nil, fmt.Errorf("%s: %w", protoset, err)
		}
	} else {
		data, err := os.ReadFile(exe)
		if err != nil {
			return nil, err
		}
		if fds, err = extractDescriptors(data); err != nil {
			return nil, fmt.Errorf("%s: %w", exe, err)
		}
	}
	files, err := protodesc.NewFiles(fds)
	if err != nil {
		return nil, fmt.Errorf("invalid telemetry schema: %w", err)
	}
	s := &schema{fds: fds}
	for name, dst := range map[string]*protoreflect.MessageDescriptor{
		"TelemetryStreamRequest":  &s.req,
		"TelemetryStreamResponse": &s.resp,
	} {
		d, err := files.FindDescriptorByName(pkg + "." + protoreflect.FullName(name))
		if err != nil {
			return nil, fmt.Errorf("schema has no %s: %w", name, err)
		}
		md, ok := d.(protoreflect.MessageDescriptor)
		if !ok {
			return nil, fmt.Errorf("%s is not a message", name)
		}
		*dst = md
	}
	return s, nil
}

// cachedSchema reloads the schema only when the source file changes, e.g. after a game patch.
func cachedSchema(exe, protoset string) func() (*schema, error) {
	var s *schema
	var mod time.Time
	return func() (*schema, error) {
		path := exe
		if protoset != "" {
			path = protoset
		}
		st, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if s != nil && st.ModTime().Equal(mod) {
			return s, nil
		}
		ns, err := loadSchema(exe, protoset)
		// The whole game binary was read; return that memory to the OS now, not minutes later (gaming PC).
		debug.FreeOSMemory()
		if err != nil {
			return nil, err
		}
		s, mod = ns, st.ModTime()
		logf("loaded telemetry schema from %s (%d files)", path, len(s.fds.File))
		return s, nil
	}
}

// extractDescriptors finds the serialized FileDescriptorProtos of the telemetry package embedded in the game binary.
func extractDescriptors(data []byte) (*descriptorpb.FileDescriptorSet, error) {
	needle := []byte("sc/game/telemetry/")
	found := map[string]*descriptorpb.FileDescriptorProto{}
	for off := 0; ; {
		i := bytes.Index(data[off:], needle)
		if i < 0 {
			break
		}
		i += off
		off = i + 1
		// A descriptor starts with field 1 (name): tag 0x0a, one length byte, then the file name.
		if i < 2 || data[i-2] != 0x0a {
			continue
		}
		l := int(data[i-1])
		if i+l > len(data) || !bytes.HasSuffix(data[i:i+l], []byte(".proto")) {
			continue
		}
		if fd := parseDescriptorAt(data, i-2); fd != nil {
			if old, ok := found[fd.GetName()]; !ok || proto.Size(fd) > proto.Size(old) {
				found[fd.GetName()] = fd
			}
		}
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("no embedded telemetry schema found")
	}
	names := make([]string, 0, len(found))
	for n := range found {
		names = append(names, n)
	}
	sort.Strings(names)
	fds := &descriptorpb.FileDescriptorSet{}
	for _, n := range names {
		fds.File = append(fds.File, found[n])
	}
	return fds, nil
}

// parseDescriptorAt returns the longest prefix starting at start that parses as a named FileDescriptorProto.
// The embedded descriptor has no length prefix, so walk top-level fields until the bytes stop looking like one.
func parseDescriptorAt(data []byte, start int) *descriptorpb.FileDescriptorProto {
	var best *descriptorpb.FileDescriptorProto
	for pos := start; pos < len(data); {
		num, typ, n := protowire.ConsumeTag(data[pos:])
		if n < 0 || num < 1 || num > 14 || (typ != protowire.BytesType && typ != protowire.VarintType) {
			break
		}
		// A second name field is the start of the next embedded file, not part of this one.
		if num == 1 && pos != start {
			break
		}
		m := protowire.ConsumeFieldValue(num, typ, data[pos+n:])
		if m < 0 {
			break
		}
		pos += n + m
		fd := &descriptorpb.FileDescriptorProto{}
		if proto.Unmarshal(data[start:pos], fd) == nil && fd.GetName() != "" {
			best = fd
		}
	}
	return best
}
