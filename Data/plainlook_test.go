package data

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestBC1SolidMatte(t *testing.T) {
	// (0,255,0): red 0, green 63 of 63, blue 0 in RGB565, both endpoints, all indices 0
	if got := bc1Solid(0, 255, 0); !bytes.Equal(got, []byte{0xE0, 0x07, 0xE0, 0x07, 0, 0, 0, 0}) {
		t.Fatalf("matte spec block = % x", got)
	}
}

func TestSmoothNormalsKeepsHardEdges(t *testing.T) {
	// A cube corner: three faces meeting at right angles, each its own two
	// triangles sharing the corner position. Every vertex should keep its own
	// face's normal, not the average of all three.
	pos := []vec3{
		{0, 0, 0}, {1, 0, 0}, {0, 1, 0}, // z = 0 face, normal -z (winding)
		{0, 0, 0}, {0, 0, 1}, {1, 0, 0}, // y = 0 face
		{0, 0, 0}, {0, 1, 0}, {0, 0, 1}, // x = 0 face
	}
	tris := [][3]int{{0, 2, 1}, {3, 5, 4}, {6, 8, 7}}
	n := smoothNormals(pos, tris)
	for f, t3 := range tris {
		want, _ := unit3(cross3(sub3(pos[t3[1]], pos[t3[0]]), sub3(pos[t3[2]], pos[t3[0]])))
		for _, v := range t3 {
			if dot3(n[v], want) < 0.999 {
				t.Fatalf("face %d vertex %d normal %v, want %v", f, v, n[v], want)
			}
		}
	}
}

// TestFixModelsAgainstHandFix runs the fix on modded boosters and bracers as
// they were before they were fixed by hand, and compares with the hand fix.
// Opt in with:
//
//	EVR_FIX_SETTINGS  a settings folder whose input-pcvr holds the unfixed mod (it is modified)
//	EVR_FIX_EXTRACT   a stock PC extract laid out as <type>/<file>
//	EVR_FIX_EXPECT    an input-pcvr holding the hand-fixed files
func TestFixModelsAgainstHandFix(t *testing.T) {
	settings, extract, expect := os.Getenv("EVR_FIX_SETTINGS"), os.Getenv("EVR_FIX_EXTRACT"), os.Getenv("EVR_FIX_EXPECT")
	if settings == "" || extract == "" || expect == "" {
		t.Skip("set EVR_FIX_SETTINGS, EVR_FIX_EXTRACT and EVR_FIX_EXPECT to run this")
	}
	SetSettingsDir(settings)
	defer SetSettingsDir("")
	s := &AppState{Settings: AppSettings{Mode: "PCVR"}}
	items := [][]string{
		{"2fd3eccaa93ffda3"}, {"3b1c6c126a0dc0a3"}, {"4ce6c8ac1018b6d7"}, {"610a7da06604db6a"},
		{"7a750e6aa957dad2"}, {"87b7a2a17bad53db"}, {"a70703f75afa27ff"},
		{"1487bf82303e9e0d", "1f33df85fa45b203"},
	}
	rep := &FixReport{}
	for _, it := range items {
		if err := fixModelsFrom(s, &dirSource{root: extract}, it, true, rep); err != nil {
			t.Fatal(err)
		}
	}
	t.Log(rep.String())

	p := s.Platform()
	staged := filepath.Join(settings, "input-pcvr")
	matT := p.TypeHash("CGMaterialResource")
	mats, _ := os.ReadDir(filepath.Join(staged, matT))
	if len(mats) != 24 {
		t.Errorf("wrote %d materials, the hand fix has 24", len(mats))
	}
	for _, e := range mats {
		got, _ := os.ReadFile(filepath.Join(staged, matT, e.Name()))
		want, err := os.ReadFile(filepath.Join(expect, matT, e.Name()))
		if err != nil {
			t.Errorf("material %s is not in the hand fix", e.Name())
			continue
		}
		g, w := parseMatSlots(got), parseMatSlots(want)
		for _, k := range []uint64{slotBaseColor, slotNormal, slotSpec, slotHeightAO, slotEmissive, slotTintMask1, slotTintMask2} {
			gv, _ := g.get(k)
			wv, _ := w.get(k)
			if gv != wv {
				t.Errorf("material %s %s = %016x, hand fix %016x", e.Name(), slotLabel(k), gv, wv)
			}
		}
	}

	texGPU := p.TextureGPUTypeHash()
	for _, stub := range []string{"2fd3eccaa92ef9b4", "2fd3eccaa925f3b0", "1568962351cb1902", "1568962351c01306", "87f9c232e75ef792"} {
		got, _ := os.ReadFile(filepath.Join(staged, texGPU, stub))
		want, _ := os.ReadFile(filepath.Join(expect, texGPU, stub))
		if !bytes.Equal(got, want) {
			t.Errorf("texture %s differs from the hand fix", stub)
		}
	}

	meshT, meshGPU := p.TypeHash("CGMeshListResource"), p.GPUTypeHash("CGMeshListResource")
	for _, it := range items {
		for _, m := range it {
			prim, _ := os.ReadFile(filepath.Join(staged, meshT, m))
			got, _ := os.ReadFile(filepath.Join(staged, meshGPU, m))
			want, _ := os.ReadFile(filepath.Join(expect, meshGPU, m))
			if len(got) != len(want) {
				t.Errorf("mesh %s: %d bytes, hand fix %d", m, len(got), len(want))
				continue
			}
			ml, err := parseMeshList(prim)
			if err != nil {
				t.Fatal(err)
			}
			// normals/tangents may differ by rounding; everything else must match
			loose := map[int]bool{}
			for _, sl := range ml.slots {
				ne, _ := sl.elem(semNormal, typeSnorm16)
				te, _ := sl.elem(semTangent, typeSnorm16)
				for v := 0; v < int(sl.vcount); v++ {
					for k := 0; k < 8; k++ {
						loose[sl.addr(ne, v)+k] = true
						loose[sl.addr(te, v)+k] = true
					}
				}
			}
			worst, bad := 0, 0
			for i := 0; i < len(got); i++ {
				if loose[i] {
					if i%2 == 0 || !loose[i-1] {
						continue
					}
					d := int(int16(binary.LittleEndian.Uint16(got[i-1:]))) - int(int16(binary.LittleEndian.Uint16(want[i-1:])))
					if d < 0 {
						d = -d
					}
					if d > worst {
						worst = d
					}
					continue
				}
				if got[i] != want[i] {
					bad++
				}
			}
			if bad > 0 || worst > 2 {
				t.Errorf("mesh %s: %d other bytes differ, largest normal/tangent difference %d", m, bad, worst)
			}
		}
	}
}

func TestHexToSymbolTopBit(t *testing.T) {
	// Half of all hashes have the top bit set; they must round-trip.
	for _, h := range []string{"beac1969cb7b8861", "e3e0266f1911dafa", "87b7a2a17bad53db", "0bc70d64a78bcdcc"} {
		v := HexToSymbol(h)
		if v == -1 || SymbolToHex(v) != h {
			t.Errorf("HexToSymbol(%q) = %d, back to %q", h, v, SymbolToHex(v))
		}
	}
}
