package stacks

import (
	"encoding/binary"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateAndMembers(t *testing.T) {
	s := Stack{Chat: "inkling", Parallel: 4, MinCtx: 64000, Transcription: "asr", TranscriptionParallel: 1,
		Speech: []Voice{{Name: "default", Model: "vox", Speaker: "shadow", Parallel: 2}, {Name: "expressive", Model: "cb"}}}
	if err := s.Validate("hermes"); err != nil {
		t.Fatal(err)
	}
	got := s.Members("hermes")
	want := []Member{
		{Entry: "hermes.chat", Model: "inkling", Role: RoleChat, Parallel: 4},
		{Entry: "hermes.speech.default", Model: "vox", Role: RoleSpeech, Voice: "default", Speaker: "shadow", Parallel: 2},
		{Entry: "hermes.speech.expressive", Model: "cb", Role: RoleSpeech, Voice: "expressive"},
		{Entry: "hermes.transcription", Model: "asr", Role: RoleTranscription, Parallel: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("members %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("member %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	for name, bad := range map[string]Stack{
		"Hermes": s,
		"auto":   s,
		"a":      {},
		"b":      {Chat: "x", Speech: []Voice{{Name: "v", Model: "m"}, {Name: "v", Model: "m"}}},
		"c":      {Chat: "x", Speech: []Voice{{Name: "v"}}},
		"d":      {Chat: "x", Speech: []Voice{{Name: "v", Model: "m", Speaker: "../x"}}},
		"e":      {Chat: "x", MinCtx: -1},
		"f":      {Chat: "x", TranscriptionParallel: 1},
	} {
		if bad.Validate(name) == nil {
			t.Errorf("stack %s %+v passed", name, bad)
		}
	}
}

func TestCheckModels(t *testing.T) {
	installed := []Model{{ID: "inkling"}, {ID: "vox", Kind: RoleSpeech}, {ID: "asr", Kind: RoleTranscription},
		{ID: "emb", Embedding: true}, {ID: "drafter", Part: true}}
	ok := Stack{Chat: "inkling", Speech: []Voice{{Name: "default", Model: "vox"}}, Transcription: "asr"}
	if err := ok.CheckModels("hermes", installed); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		s    Stack
		want string
	}{
		"inkling": {ok, "an installed model has this ID"},
		"a":       {Stack{Chat: "missing"}, "not installed"},
		"b":       {Stack{Chat: "vox"}, "is a speech model"},
		"c":       {Stack{Chat: "inkling", Speech: []Voice{{Name: "v", Model: "inkling"}}}, "is a chat model"},
		"d":       {Stack{Chat: "emb"}, "embedding"},
		"e":       {Stack{Chat: "drafter"}, "drafter"},
		"f":       {Stack{Chat: "inkling", Transcription: "vox"}, "is a speech model"},
	} {
		err := c.s.CheckModels(name, installed)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestLoadMissing(t *testing.T) {
	f, err := Load(filepath.Join(t.TempDir(), FileName))
	if err != nil || f.Stacks == nil || len(f.Stacks) != 0 {
		t.Fatalf("%+v %v", f, err)
	}
	f.Stacks["hermes"] = Stack{Chat: "a", Speech: []Voice{{Name: "default", Model: "v", Speaker: "s"}}}
	if got := f.Uses("v"); len(got) != 1 || got[0] != "hermes" {
		t.Errorf("uses %v", got)
	}
	if got := f.UsesSpeaker("s"); len(got) != 1 {
		t.Errorf("uses speaker %v", got)
	}
}

func wav(seconds int) []byte {
	const rate = 16000
	data := make([]byte, rate*2*seconds)
	b := []byte("RIFF\x00\x00\x00\x00WAVEfmt ")
	fmtChunk := make([]byte, 20)
	binary.LittleEndian.PutUint32(fmtChunk[0:], 16)
	binary.LittleEndian.PutUint16(fmtChunk[4:], 1)
	binary.LittleEndian.PutUint16(fmtChunk[6:], 1)
	binary.LittleEndian.PutUint32(fmtChunk[8:], rate)
	binary.LittleEndian.PutUint32(fmtChunk[12:], rate*2)
	binary.LittleEndian.PutUint16(fmtChunk[16:], 2)
	binary.LittleEndian.PutUint16(fmtChunk[18:], 16)
	b = append(b, fmtChunk...)
	b = append(b, []byte("LIST\x04\x00\x00\x00INFO")...)
	b = append(b, []byte("data")...)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data)))
	return append(b, data...)
}

// mp3 builds n MPEG-1 Layer III frames at 128 kbps and 44.1 kHz, after an
// ID3v2 tag.
func mp3(n int) []byte {
	b := []byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, 10}
	b = append(b, make([]byte, 10)...)
	frame := make([]byte, 417) // 1152/8*128000/44100
	binary.BigEndian.PutUint32(frame, 0xfffb9000)
	for range n {
		b = append(b, frame...)
	}
	return append(b, []byte("TAG")...)
}

func TestClipInfo(t *testing.T) {
	f, secs, err := ClipInfo(wav(3))
	if err != nil || f != FormatWAV || secs != 3 {
		t.Errorf("wav: %s %v %v", f, secs, err)
	}
	f, secs, err = ClipInfo(mp3(100))
	if err != nil || f != FormatMP3 || secs < 2.6 || secs > 2.62 {
		t.Errorf("mp3: %s %v %v", f, secs, err)
	}
	for name, b := range map[string][]byte{
		"text":     []byte("hello world"),
		"empty id": {'I', 'D', '3', 4, 0, 0, 0, 0, 0, 0},
		"no data":  wav(1)[:44],
	} {
		if _, _, err := ClipInfo(b); err == nil {
			t.Errorf("%s passed", name)
		}
	}
}
