package qemu

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeQMP answers QMP on a socket of its own as QEMU does, a screendump by dump with the file QEMU
// would write: an error answered is QEMU's refusal.
func fakeQMP(t *testing.T, dump func(file string) error) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "qmp")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			dec, enc := json.NewDecoder(c), json.NewEncoder(c)
			_ = enc.Encode(map[string]any{"QMP": map[string]any{}})
			for {
				var m struct {
					Execute   string `json:"execute"`
					Arguments struct {
						Filename string `json:"filename"`
					} `json:"arguments"`
				}
				if dec.Decode(&m) != nil {
					break
				}
				var answer any = map[string]any{"return": map[string]any{}}
				if m.Execute == "screendump" {
					if err := dump(m.Arguments.Filename); err != nil {
						answer = map[string]any{"error": map[string]any{"desc": err.Error()}}
					}
				}
				_ = enc.Encode(answer)
			}
			c.Close()
		}
	}()
	return sock
}

func screenPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 4, 3))
	img.SetNRGBA(1, 2, color.NRGBA{0x00, 0xE5, 0xFF, 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// Shot is the screen QEMU wrote, as an image: once its file is whole, which QMP's answer does not
// say - a file written short is read again a moment later, a file never whole is an error, as is a
// screendump QEMU refused.
func TestShotIsTheWholeScreen(t *testing.T) {
	whole := screenPNG(t)
	for _, c := range []struct {
		name string
		dump func(file string) error
		ok   bool
	}{
		{"whole", func(f string) error { return os.WriteFile(f, whole, 0o644) }, true},
		{"whole a moment later", func(f string) error {
			if err := os.WriteFile(f, whole[:len(whole)/2], 0o644); err != nil {
				return err
			}
			time.AfterFunc(300*time.Millisecond, func() { _ = os.WriteFile(f, whole, 0o644) })
			return nil
		}, true},
		{"never whole", func(f string) error { return os.WriteFile(f, whole[:len(whole)/2], 0o644) }, false},
		{"refused", func(string) error { return os.ErrPermission }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := Attach(fakeQMP(t, c.dump), 3)
			path := filepath.Join(t.TempDir(), "screen.png")
			img, err := v.Shot(path)
			if (err == nil) != c.ok {
				t.Fatalf("Shot = %v, want an image: %v", err, c.ok)
			}
			if perr := v.PNG(path); (perr == nil) != c.ok {
				t.Errorf("PNG = %v, want the file: %v", perr, c.ok)
			}
			if !c.ok {
				if img != nil {
					t.Errorf("an image from a screen not shot: %v", img.Bounds())
				}
				return
			}
			if img.Bounds() != image.Rect(0, 0, 4, 3) {
				t.Errorf("bounds %v", img.Bounds())
			}
			if r, g, b, _ := img.At(1, 2).RGBA(); r != 0 || g>>8 != 0xE5 || b>>8 != 0xFF {
				t.Errorf("the pixel shot is %x %x %x", r, g, b)
			}
		})
	}
}
