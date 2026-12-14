package data

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Fixing up imported chassis, booster and bracer models, and taking the
// player's tint and emissive colour off them (PC only).
//
// What goes wrong with an imported model, as seen on boosters and bracers:
//   - Older imports wrote the colour texture over the model's emissive map, so
//     it glowed in the player's emissive colour, while the base colour slot kept
//     the stock texture (wrapped onto the new UVs).
//   - The other textures were replaced by 4x4 white stubs. In the spec map white
//     means fully metallic, so the model looked black or chrome-like.
//   - Normals and tangents were packed as 10:10:10:2 where these meshes declare
//     snorm16, so the game read garbage and shaded the model in moving dark
//     patches.
//   - The import writes the same geometry into every LOD slot, but each LOD draws
//     with its own material, whose textures belong to the stock LOD's UVs.
//
// FixModels repairs all of that in the staged files. With removeTints it also
// points every tint mask and emissive map of the item's own materials at the
// game's black 8x8 stub texture, so no tint or emissive colour applies.
// A material that other items also use is left alone and reported.

// Texture slot keys in a material's (slot, texture) table: the name hashes of
// the slot names. Each appears once per material, followed by its texture.
const (
	slotBaseColor  uint64 = 0x01bc8bf07fbfc184 // shading_basecolormap
	slotNormal     uint64 = 0x760ba3c3f12eed10 // shading_normalmap
	slotSpec       uint64 = 0x2c714411035f192e // shading_specmap
	slotHeightAO   uint64 = 0x1ea5d65d02ed2414 // shading_heightaomap
	slotEmissive   uint64 = 0xf55db9261547732a // emissive_map
	slotTintMask1  uint64 = 0x94ffd3d8117518b9 // layer0_primary_blend_mask
	slotTintMask2  uint64 = 0x7abbb0b3b865219b // layer0_secondary_blend_mask
	blackStubTex   uint64 = 0x4ae6b4e577d09de7 // engine 8x8 BC4 stub, all zero; every model archive loads it
	smoothAngleDeg        = 50.0               // faces within this angle share a smoothed normal
)

// Matte BC1 4x4 stubs: spec = not metal, fully rough; height/AO = no occlusion.
var (
	matteSpecBlock     = bc1Solid(0, 255, 0)
	matteHeightAOBlock = bc1Solid(0, 255, 128)
)

// FixReport says what FixModels changed and what it left alone.
type FixReport struct {
	Changed []string
	Skipped []string
}

func (r *FixReport) changed(f string, a ...any) { r.Changed = append(r.Changed, fmt.Sprintf(f, a...)) }
func (r *FixReport) skipped(f string, a ...any) { r.Skipped = append(r.Skipped, fmt.Sprintf(f, a...)) }

// String is the report as dialog text.
func (r *FixReport) String() string {
	var b strings.Builder
	if len(r.Changed) == 0 {
		b.WriteString("Nothing needed changing.\n")
	} else {
		b.WriteString("Changed:\n")
		for _, c := range r.Changed {
			b.WriteString("  " + c + "\n")
		}
	}
	if len(r.Skipped) > 0 {
		b.WriteString("Left alone:\n")
		for _, c := range r.Skipped {
			b.WriteString("  " + c + "\n")
		}
	}
	return b.String()
}

// ItemModels lists the model hashes a chassis, booster or bracer entry uses.
func ItemModels(category string, e CosmeticEntry) []string {
	var syms []int64
	switch category {
	case "Chassis":
		syms = []int64{e.CEntry.AssetSymbol12, e.CEntry.AssetSymbol6}
	case "Boosters":
		syms = []int64{e.CEntry.AssetSymbol12}
	case "Bracers":
		syms = []int64{e.CEntry.AssetSymbol9, e.CEntry.AssetSymbol6}
	}
	var out []string
	for _, s := range syms {
		if s != -1 && s != 0 {
			out = append(out, SymbolToHex(s))
		}
	}
	return out
}

// ModdedItems lists the entries of a category whose model mesh is staged.
func (s *AppState) ModdedItems(category string) []int {
	p := s.Platform()
	meshT := p.TypeHash("CGMeshListResource")
	var out []int
	for _, idx := range s.CategoryIndices[category] {
		for _, m := range ItemModels(category, s.CosmeticList.CosmeticEntries[idx]) {
			if stagedName(filepath.Join(s.StagingDir(), meshT), m) != "" {
				out = append(out, idx)
				break
			}
		}
	}
	return out
}

// FixModels repairs one item's models (see the top of this file). models are
// the item's model hashes: they are the only scenes allowed to share a material
// that gets changed.
func (s *AppState) FixModels(models []string, removeTints bool, rep *FixReport) error {
	if s.Platform() != PlatformPC {
		return fmt.Errorf("model fixes are for PC data only")
	}
	pkg, err := openPackageReader(s.Settings.EchoVRDataPath)
	if err != nil {
		return err
	}
	return fixModelsFrom(s, &pkgSource{dataDir: s.Settings.EchoVRDataPath, pkg: pkg}, models, removeTints, rep)
}

// fixModelsFrom is FixModels with the unmodified game data read from base.
func fixModelsFrom(s *AppState, base baseSource, models []string, removeTints bool, rep *FixReport) error {
	st := newResStore(s, base)
	allowed := map[string]bool{}
	var norm []string
	for _, m := range models {
		if v := HexToSymbol(m); v != -1 {
			allowed[SymbolToHex(v)] = true
			norm = append(norm, SymbolToHex(v))
		}
	}
	for _, m := range norm {
		if err := st.fixModel(m, allowed, removeTints, rep); err != nil {
			return fmt.Errorf("model %s: %w", m, err)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Staged-or-package resource access

type resStore struct {
	staging                                         string
	matT, sceneT, meshT, meshGPU, texT, texGPU, arT string
	base                                            baseSource
	stagedMats                                      map[uint64]bool
	backup                                          string
}

// baseSource is where the game's own resources come from: the package, or an
// extracted copy laid out as <type>/<file> (tests).
type baseSource interface {
	read(typ, hex string) ([]byte, error)
	has(typ string, v uint64) bool
	list(typ string) []string
}

type pkgSource struct {
	dataDir string
	pkg     *packageReader
}

func (p *pkgSource) read(typ, hex string) ([]byte, error) {
	return ReadPackageAsset(p.dataDir, typ, hex)
}
func (p *pkgSource) has(typ string, v uint64) bool {
	_, ok := p.pkg.index[assetKey{HexToSymbol(typ), int64(v)}]
	return ok
}
func (p *pkgSource) list(typ string) []string {
	t := HexToSymbol(typ)
	var out []string
	for k := range p.pkg.index {
		if k.typ == t {
			out = append(out, SymbolToHex(k.file))
		}
	}
	return out
}

type dirSource struct{ root string }

func (d *dirSource) read(typ, hex string) ([]byte, error) {
	if p := stagedName(filepath.Join(d.root, typ), hex); p != "" {
		return os.ReadFile(p)
	}
	return nil, os.ErrNotExist
}
func (d *dirSource) has(typ string, v uint64) bool {
	return stagedName(filepath.Join(d.root, typ), SymbolToHex(int64(v))) != ""
}
func (d *dirSource) list(typ string) []string {
	ents, _ := os.ReadDir(filepath.Join(d.root, typ))
	var out []string
	for _, e := range ents {
		if v := HexToSymbol(e.Name()); v != -1 {
			out = append(out, SymbolToHex(v))
		}
	}
	return out
}

func newResStore(s *AppState, base baseSource) *resStore {
	p := s.Platform()
	r := &resStore{
		staging: s.StagingDir(), base: base,
		matT: p.TypeHash("CGMaterialResource"), sceneT: p.TypeHash("CGSceneResource"),
		meshT: p.TypeHash("CGMeshListResource"), meshGPU: p.GPUTypeHash("CGMeshListResource"),
		texT: p.TextureMetaTypeHash(), texGPU: p.TextureGPUTypeHash(), arT: p.TypeHash("CArchiveResource"),
		stagedMats: map[uint64]bool{},
	}
	if ents, err := os.ReadDir(filepath.Join(r.staging, r.matT)); err == nil {
		for _, e := range ents {
			if v := HexToSymbol(e.Name()); v != -1 {
				r.stagedMats[uint64(v)] = true
			}
		}
	}
	return r
}

// stagedName returns the path of a staged file under dir, whether it is named
// with or without leading zeros, or "" if there is none.
func stagedName(dir, hex string) string {
	if strings.Trim(hex, "0") == "" {
		return ""
	}
	for _, n := range []string{strings.TrimLeft(hex, "0"), fmt.Sprintf("%016s", hex)} {
		p := filepath.Join(dir, n)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

func (r *resStore) staged(typ, hex string) string {
	return stagedName(filepath.Join(r.staging, typ), hex)
}

func (r *resStore) read(typ, hex string) ([]byte, error) {
	if p := r.staged(typ, hex); p != "" {
		return os.ReadFile(p)
	}
	return r.base.read(typ, hex)
}

func (r *resStore) inPackage(typ string, v uint64) bool { return r.base.has(typ, v) }

func (r *resStore) isMaterial(v uint64) bool {
	return v != 0 && v != ^uint64(0) && (r.stagedMats[v] || r.inPackage(r.matT, v))
}

// write stages b, backing up a staged file it replaces. Unchanged content is
// not written.
func (r *resStore) write(typ, hex string, b []byte) (bool, error) {
	path := r.staged(typ, hex)
	if path != "" {
		old, err := os.ReadFile(path)
		if err == nil && bytes.Equal(old, b) {
			return false, nil
		}
		if err == nil {
			if r.backup == "" {
				r.backup = filepath.Join(GetSettingsDir(), "mod_backups", "modelfix_"+time.Now().Format("20060102_150405"))
			}
			bk := filepath.Join(r.backup, typ, filepath.Base(path))
			if _, e := os.Stat(bk); e != nil {
				if err := os.MkdirAll(filepath.Dir(bk), 0755); err != nil {
					return false, err
				}
				if err := os.WriteFile(bk, old, 0644); err != nil {
					return false, err
				}
			}
		}
	} else {
		if old, err := r.base.read(typ, hex); err == nil && bytes.Equal(old, b) {
			return false, nil
		}
		path = filepath.Join(r.staging, typ, strings.TrimLeft(hex, "0"))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return false, err
	}
	return true, os.WriteFile(path, b, 0644)
}

// sceneUsers returns the scenes (staged ones win over the package's) that
// mention material m.
func (r *resStore) sceneUsers(m uint64) []string {
	key := u64bytes(m)
	seen := map[string]bool{}
	var out []string
	if ents, err := os.ReadDir(filepath.Join(r.staging, r.sceneT)); err == nil {
		for _, e := range ents {
			v := HexToSymbol(e.Name())
			if v == -1 {
				continue
			}
			h := SymbolToHex(v)
			seen[h] = true
			if b, err := os.ReadFile(filepath.Join(r.staging, r.sceneT, e.Name())); err == nil && bytes.Contains(b, key) {
				out = append(out, h)
			}
		}
	}
	for _, h := range r.baseScenes() {
		if seen[h] {
			continue
		}
		if b := baseSceneBytes(r, h); b != nil && bytes.Contains(b, key) {
			out = append(out, h)
		}
	}
	return out
}

// The game's scenes are read once per base source (a repack opens a new
// package reader, so a new source).
var (
	sceneCacheMu  sync.Mutex
	sceneCacheFor baseSource
	sceneCache    = map[string][]byte{}
	sceneList     []string
)

func (r *resStore) baseScenes() []string {
	sceneCacheMu.Lock()
	defer sceneCacheMu.Unlock()
	r.resetSceneCache()
	if sceneList == nil {
		sceneList = r.base.list(r.sceneT)
	}
	return sceneList
}

func (r *resStore) resetSceneCache() {
	if !sameSource(sceneCacheFor, r.base) {
		sceneCacheFor, sceneCache, sceneList = r.base, map[string][]byte{}, nil
	}
}

func sameSource(a, b baseSource) bool {
	pa, ok1 := a.(*pkgSource)
	pb, ok2 := b.(*pkgSource)
	if ok1 && ok2 {
		return pa.pkg == pb.pkg
	}
	da, ok1 := a.(*dirSource)
	db, ok2 := b.(*dirSource)
	return ok1 && ok2 && da.root == db.root
}

func baseSceneBytes(r *resStore, h string) []byte {
	sceneCacheMu.Lock()
	defer sceneCacheMu.Unlock()
	r.resetSceneCache()
	if b, ok := sceneCache[h]; ok {
		return b
	}
	b, err := r.base.read(r.sceneT, h)
	if err != nil {
		b = nil
	}
	sceneCache[h] = b
	return b
}

// ---------------------------------------------------------------------------
// One model

type matSlots struct {
	data []byte
	at   map[uint64]int // slot key -> offset of its texture value
}

func parseMatSlots(b []byte) *matSlots {
	m := &matSlots{data: append([]byte(nil), b...), at: map[uint64]int{}}
	for _, k := range []uint64{slotBaseColor, slotNormal, slotSpec, slotHeightAO, slotEmissive, slotTintMask1, slotTintMask2} {
		key := u64bytes(k)
		if i := bytes.Index(m.data, key); i >= 0 && i+16 <= len(m.data) && bytes.Count(m.data, key) == 1 {
			m.at[k] = i + 8
		}
	}
	return m
}

func (m *matSlots) get(k uint64) (uint64, bool) {
	i, ok := m.at[k]
	if !ok {
		return 0, false
	}
	return binary.LittleEndian.Uint64(m.data[i:]), true
}

func (m *matSlots) set(k, v uint64) {
	if i, ok := m.at[k]; ok {
		binary.LittleEndian.PutUint64(m.data[i:], v)
	}
}

func (r *resStore) fixModel(model string, allowed map[string]bool, removeTints bool, rep *FixReport) error {
	scene, err := r.read(r.sceneT, model)
	if err != nil {
		rep.skipped("%s: no scene (%v)", model, err)
		return nil
	}
	prim, err := r.read(r.meshT, model)
	if err != nil {
		rep.skipped("%s: no mesh (%v)", model, err)
		return nil
	}
	gpu, err := r.read(r.meshGPU, model)
	if err != nil {
		rep.skipped("%s: no mesh data (%v)", model, err)
		return nil
	}
	ml, err := parseMeshList(prim)
	if err != nil {
		return err
	}
	stubOK := false
	if ar, err := r.read(r.arT, model); err == nil {
		stubOK = bytes.Contains(ar, u64bytes(blackStubTex))
	}

	// Scene material table: material index -> material. Its entries are
	// (shader set u64, material u64, shader u32, material index u32), all with
	// the same shader set, so candidates are grouped by the word in front and
	// the largest group wins.
	type cand struct {
		m  uint64
		mi uint32
	}
	groups := map[uint64][]cand{}
	var groupOrder []uint64
	for o := 8; o+16 <= len(scene); o++ {
		v := binary.LittleEndian.Uint64(scene[o:])
		if !r.isMaterial(v) {
			continue
		}
		sh, mi := binary.LittleEndian.Uint32(scene[o+8:]), binary.LittleEndian.Uint32(scene[o+12:])
		if mi < 64 && sh < 256 {
			set := binary.LittleEndian.Uint64(scene[o-8:])
			if _, ok := groups[set]; !ok {
				groupOrder = append(groupOrder, set)
			}
			groups[set] = append(groups[set], cand{v, mi})
		}
	}
	var best []cand
	for _, g := range groupOrder {
		if len(groups[g]) > len(best) {
			best = groups[g]
		}
	}
	byIndex := map[uint32]uint64{}
	var order []uint64
	for _, c := range best {
		if _, ok := byIndex[c.mi]; !ok {
			byIndex[c.mi] = c.m
			order = append(order, c.m)
		}
	}
	if len(order) == 0 {
		rep.skipped("%s: no materials found in its scene", model)
		return nil
	}

	mats := map[uint64]*matSlots{}
	for _, m := range order {
		b, err := r.read(r.matT, SymbolToHex(int64(m)))
		if err != nil {
			continue
		}
		mats[m] = parseMatSlots(b)
	}

	// The draw that first uses each piece of geometry is its source: LOD slots
	// aliasing the same vertices and indices take that draw's textures.
	type geoKey struct{ start, ib, first uint32 }
	source := map[uint64]uint64{} // material -> source material
	firstAt := map[geoKey]uint64{}
	for _, sl := range ml.slots {
		for _, d := range sl.draws {
			m, ok := byIndex[d.mat]
			if !ok {
				continue
			}
			k := geoKey{sl.start, sl.ibOff, d.iFirst}
			if src, ok := firstAt[k]; ok {
				if _, seen := source[m]; !seen {
					source[m] = src
				}
			} else {
				firstAt[k] = m
				if _, seen := source[m]; !seen {
					source[m] = m
				}
			}
		}
	}

	// Colour left in the emissive slot by an older import: the emissive texture
	// is staged at full size while the base colour is still the stock one.
	colourFromEmissive := map[uint64]bool{}
	emissiveIsCopy := map[uint64]bool{}
	for m, ms := range mats {
		if source[m] != m {
			continue
		}
		em, ok1 := ms.get(slotEmissive)
		base, ok2 := ms.get(slotBaseColor)
		if !ok1 || !ok2 || em == blackStubTex {
			continue
		}
		emHex, baseHex := SymbolToHex(int64(em)), SymbolToHex(int64(base))
		emPath, basePath := r.staged(r.texGPU, emHex), r.staged(r.texGPU, baseHex)
		switch {
		case emPath != "" && basePath == "" && r.textureWidth(emHex) >= 16:
			colourFromEmissive[m] = true
		case emPath != "" && basePath != "" && sameFile(emPath, basePath):
			// the import copied the colour into both: only the glow goes
			emissiveIsCopy[m] = true
		}
	}

	for _, m := range order {
		ms, ok := mats[m]
		if !ok {
			continue
		}
		mHex := SymbolToHex(int64(m))
		ms = &matSlots{data: append([]byte(nil), ms.data...), at: ms.at}
		src := m
		if s, ok := source[m]; ok {
			src = s
		}
		srcSlots := mats[src]
		if srcSlots == nil {
			srcSlots = ms
		}
		var what []string
		for _, k := range []uint64{slotBaseColor, slotNormal, slotSpec, slotHeightAO} {
			v, ok := srcSlots.get(k)
			if !ok {
				continue
			}
			if k == slotBaseColor && colourFromEmissive[src] {
				v, _ = srcSlots.get(slotEmissive)
			}
			if cur, ok := ms.get(k); ok && cur != v {
				ms.set(k, v)
				what = append(what, slotLabel(k))
			}
		}
		stubs := []uint64{}
		if removeTints {
			stubs = append(stubs, slotTintMask1, slotTintMask2, slotEmissive)
		} else if colourFromEmissive[src] || emissiveIsCopy[src] {
			stubs = append(stubs, slotEmissive)
		}
		for _, k := range stubs {
			if cur, ok := ms.get(k); ok && cur != blackStubTex {
				if !stubOK {
					rep.skipped("material %s: %s kept (the model does not load the black stub texture)", mHex, slotLabel(k))
					continue
				}
				ms.set(k, blackStubTex)
				what = append(what, slotLabel(k)+" off")
			}
		}
		if len(what) > 0 {
			others := 0
			for _, u := range r.sceneUsers(m) {
				if !allowed[u] {
					others++
				}
			}
			if others > 0 {
				rep.skipped("material %s: also used by %d other model(s), so its %s stay", mHex, others, strings.Join(what, ", "))
				continue
			}
			if ok, err := r.write(r.matT, mHex, ms.data); err != nil {
				return err
			} else if ok {
				rep.changed("material %s: %s", mHex, strings.Join(what, ", "))
			}
		}
	}

	// White 4x4 stubs from an older import in the spec and height/AO slots.
	done := map[uint64]bool{}
	for m, ms := range mats {
		if source[m] != m {
			continue
		}
		for k, block := range map[uint64][]byte{slotSpec: matteSpecBlock, slotHeightAO: matteHeightAOBlock} {
			t, ok := ms.get(k)
			if !ok || done[t] {
				continue
			}
			done[t] = true
			tHex := SymbolToHex(int64(t))
			p := r.staged(r.texGPU, tHex)
			if p == "" {
				continue
			}
			dds, err := os.ReadFile(p)
			if err != nil || !isBC1Stub4x4(dds) {
				continue
			}
			out := append([]byte(nil), dds...)
			copy(out[148:], block)
			if ok, err := r.write(r.texGPU, tHex, out); err != nil {
				return err
			} else if ok {
				rep.changed("texture %s: %s made matte", tHex, slotLabel(k))
			}
		}
	}

	// Normals and tangents, in staged meshes only (stock meshes are fine).
	if r.staged(r.meshGPU, model) != "" {
		out, fixed, err := fixMeshNormals(ml, gpu)
		if err != nil {
			rep.skipped("%s: normals not checked (%v)", model, err)
		} else if fixed > 0 {
			if ok, err := r.write(r.meshGPU, model, out); err != nil {
				return err
			} else if ok {
				rep.changed("mesh %s: normals and tangents rebuilt in %d slot(s)", model, fixed)
			}
		}
	}
	return nil
}

func slotLabel(k uint64) string {
	switch k {
	case slotBaseColor:
		return "base colour"
	case slotNormal:
		return "normal map"
	case slotSpec:
		return "spec"
	case slotHeightAO:
		return "height/AO"
	case slotEmissive:
		return "emissive"
	case slotTintMask1, slotTintMask2:
		return "tint mask"
	}
	return fmt.Sprintf("%016x", k)
}

// textureWidth reads a texture's width from its header (0 if unknown).
func (r *resStore) textureWidth(hex string) uint32 {
	b, err := r.read(r.texT, hex)
	if err != nil || len(b) < 0xC8 {
		return 0
	}
	return binary.LittleEndian.Uint32(b[0xC4:])
}

func sameFile(a, b string) bool {
	x, err1 := os.ReadFile(a)
	y, err2 := os.ReadFile(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}

func isBC1Stub4x4(dds []byte) bool {
	return len(dds) == 156 && string(dds[:4]) == "DDS " &&
		binary.LittleEndian.Uint32(dds[12:]) == 4 && binary.LittleEndian.Uint32(dds[16:]) == 4 &&
		binary.LittleEndian.Uint32(dds[128:]) == 71
}

// bc1Solid is one BC1 block of a single colour.
func bc1Solid(r, g, b uint8) []byte {
	c := uint16(r>>3)<<11 | uint16(g>>2)<<5 | uint16(b>>3)
	out := make([]byte, 8)
	binary.LittleEndian.PutUint16(out[0:], c)
	binary.LittleEndian.PutUint16(out[2:], c)
	return out
}

func u64bytes(v uint64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, v)
	return b
}

// ---------------------------------------------------------------------------
// Mesh lists (CGMeshListResource): ten arrays of fixed-size records, each a
// u32 count followed by its records. 0: slots (draw range at +52/+56),
// 1: draws (material index at +40, first index at +76), 2: vertex buffers
// (declaration in the first 0x120 bytes, data start +0x128, stream 0 size
// +0x130, vertex count +0x13C), 5: index buffers (offset, count, index size).

var meshArraySizes = [10]int{0x98, 0x70, 0x150, 0x150, 0x10, 0x10, 0x04, 0x04, 0x10, 0x18}

type vertElem struct{ sem, off, typ, usage, size, stream uint8 }

type meshDraw struct{ mat, iFirst uint32 }

type meshSlot struct {
	draws                  []meshDraw
	decl                   []vertElem
	start, s0size, vcount  uint32
	ibOff, ibCount, ibSize uint32
}

type meshList struct{ slots []meshSlot }

func parseMeshList(prim []byte) (*meshList, error) {
	var base, count [10]int
	off := 0
	for i, size := range meshArraySizes {
		if off+4 > len(prim) {
			return nil, fmt.Errorf("mesh list too short")
		}
		count[i] = int(binary.LittleEndian.Uint32(prim[off:]))
		base[i] = off + 4
		off = base[i] + count[i]*size
		if off > len(prim) {
			return nil, fmt.Errorf("mesh list array %d runs past the end", i)
		}
	}
	u32 := func(o int) uint32 { return binary.LittleEndian.Uint32(prim[o:]) }
	ml := &meshList{}
	for i := 0; i < count[2]; i++ {
		rec := base[2] + i*0x150
		sl := meshSlot{start: u32(rec + 0x128), s0size: u32(rec + 0x130), vcount: u32(rec + 0x13C)}
		for k := 0; k < 36; k++ {
			e := prim[rec+k*8 : rec+k*8+8]
			if e[0] == 0xFF || e[1] == 0xFF {
				break
			}
			sl.decl = append(sl.decl, vertElem{sem: e[0], off: e[1], typ: e[2], usage: e[4], size: e[5], stream: e[6]})
		}
		if i < count[5] {
			ib := base[5] + i*0x10
			sl.ibOff, sl.ibCount, sl.ibSize = u32(ib), u32(ib+4), u32(ib+8)
		}
		if i < count[0] {
			first, n := int(u32(base[0]+i*0x98+52)), int(u32(base[0]+i*0x98+56))
			for d := first; d < first+n && d < count[1]; d++ {
				dr := base[1] + d*0x70
				sl.draws = append(sl.draws, meshDraw{mat: u32(dr + 40), iFirst: u32(dr + 76)})
			}
		}
		ml.slots = append(ml.slots, sl)
	}
	return ml, nil
}

const (
	semPosition = 0
	semNormal   = 2
	semTangent  = 3
	semUV       = 4
	typeFloat   = 8
	typeSnorm16 = 5
)

func (sl *meshSlot) elem(sem, typ uint8) (vertElem, bool) {
	for _, e := range sl.decl {
		if e.sem == sem && e.typ == typ && e.usage == 0 {
			return e, true
		}
	}
	return vertElem{}, false
}

func (sl *meshSlot) stride(stream uint8) int {
	s := 0
	for _, e := range sl.decl {
		if e.stream == stream && int(e.off)+int(e.size) > s {
			s = int(e.off) + int(e.size)
		}
	}
	return s
}

func (sl *meshSlot) addr(e vertElem, v int) int {
	base := int(sl.start)
	if e.stream == 1 {
		base += int(sl.s0size)
	}
	return base + v*sl.stride(e.stream) + int(e.off)
}

// fixMeshNormals rebuilds the normals and tangents of every slot whose stored
// ones are not unit snorm16 vectors. Returns the new GPU data and how many
// slots it rebuilt.
func fixMeshNormals(ml *meshList, gpu []byte) ([]byte, int, error) {
	out := append([]byte(nil), gpu...)
	fixed := 0
	doneStart := map[uint32]bool{}
	for si := range ml.slots {
		sl := &ml.slots[si]
		if doneStart[sl.start] || sl.vcount == 0 {
			continue
		}
		pe, ok1 := sl.elem(semPosition, typeFloat)
		ne, ok2 := sl.elem(semNormal, typeSnorm16)
		te, ok3 := sl.elem(semTangent, typeSnorm16)
		ue, ok4 := sl.elem(semUV, typeFloat)
		if !(ok1 && ok2 && ok3 && ok4) {
			continue
		}
		n := int(sl.vcount)
		if sl.addr(ne, n-1)+8 > len(gpu) || sl.addr(te, n-1)+8 > len(gpu) || sl.addr(pe, n-1)+12 > len(gpu) {
			return nil, 0, fmt.Errorf("slot %d vertices run past the data", si)
		}
		bad := 0
		for v := 0; v < n; v++ {
			nl := snormLen(gpu[sl.addr(ne, v):])
			tl := snormLen(gpu[sl.addr(te, v):])
			w := int16(binary.LittleEndian.Uint16(gpu[sl.addr(te, v)+6:]))
			if math.Abs(nl-1) > 0.02 || math.Abs(tl-1) > 0.02 || (w != 32767 && w != -32767) {
				bad++
			}
		}
		if bad*100 <= n {
			continue
		}
		pos := make([][3]float64, n)
		uv := make([][2]float64, n)
		for v := 0; v < n; v++ {
			a := sl.addr(pe, v)
			for k := 0; k < 3; k++ {
				pos[v][k] = float64(math.Float32frombits(binary.LittleEndian.Uint32(gpu[a+4*k:])))
			}
			a = sl.addr(ue, v)
			for k := 0; k < 2; k++ {
				uv[v][k] = float64(math.Float32frombits(binary.LittleEndian.Uint32(gpu[a+4*k:])))
			}
		}
		tris, err := readTriangles(sl, gpu, n)
		if err != nil {
			return nil, 0, fmt.Errorf("slot %d: %w", si, err)
		}
		nrm := smoothNormals(pos, tris)
		tan, hand := tangentsFromUV(pos, uv, nrm, tris)
		for v := 0; v < n; v++ {
			putSnorm4(out[sl.addr(ne, v):], nrm[v][0], nrm[v][1], nrm[v][2], 0)
			putSnorm4(out[sl.addr(te, v):], tan[v][0], tan[v][1], tan[v][2], hand[v])
		}
		doneStart[sl.start] = true
		fixed++
	}
	return out, fixed, nil
}

func readTriangles(sl *meshSlot, gpu []byte, n int) ([][3]int, error) {
	size := int(sl.ibSize)
	if size != 2 && size != 4 {
		return nil, fmt.Errorf("index size %d", size)
	}
	end := int(sl.ibOff) + int(sl.ibCount)*size
	if end > len(gpu) {
		return nil, fmt.Errorf("indices run past the data")
	}
	tris := make([][3]int, 0, sl.ibCount/3)
	for i := 0; i+2 < int(sl.ibCount); i += 3 {
		var t [3]int
		for k := 0; k < 3; k++ {
			o := int(sl.ibOff) + (i+k)*size
			if size == 2 {
				t[k] = int(binary.LittleEndian.Uint16(gpu[o:]))
			} else {
				t[k] = int(binary.LittleEndian.Uint32(gpu[o:]))
			}
			if t[k] >= n {
				return nil, fmt.Errorf("index %d out of range", t[k])
			}
		}
		tris = append(tris, t)
	}
	return tris, nil
}

func snormLen(b []byte) float64 {
	var s float64
	for k := 0; k < 3; k++ {
		f := float64(int16(binary.LittleEndian.Uint16(b[2*k:]))) / 32767
		s += f * f
	}
	return math.Sqrt(s)
}

func putSnorm4(b []byte, x, y, z, w float64) {
	for k, f := range []float64{x, y, z, w} {
		v := math.Round(math.Max(-1, math.Min(1, f)) * 32767)
		binary.LittleEndian.PutUint16(b[2*k:], uint16(int16(v)))
	}
}

type vec3 = [3]float64

func sub3(a, b vec3) vec3           { return vec3{a[0] - b[0], a[1] - b[1], a[2] - b[2]} }
func add3(a, b vec3) vec3           { return vec3{a[0] + b[0], a[1] + b[1], a[2] + b[2]} }
func scale3(a vec3, s float64) vec3 { return vec3{a[0] * s, a[1] * s, a[2] * s} }
func dot3(a, b vec3) float64        { return a[0]*b[0] + a[1]*b[1] + a[2]*b[2] }
func cross3(a, b vec3) vec3 {
	return vec3{a[1]*b[2] - a[2]*b[1], a[2]*b[0] - a[0]*b[2], a[0]*b[1] - a[1]*b[0]}
}
func unit3(a vec3) (vec3, bool) {
	l := math.Sqrt(dot3(a, a))
	if l < 1e-12 {
		return vec3{}, false
	}
	return scale3(a, 1/l), true
}

// smoothNormals: area-weighted face normals around each vertex's position
// (welded across UV seams), counting only faces within smoothAngleDeg of the
// vertex's own faces, so hard edges stay hard.
func smoothNormals(pos []vec3, tris [][3]int) []vec3 {
	n := len(pos)
	fn := make([]vec3, len(tris)) // length = twice the area
	fu := make([]vec3, len(tris))
	own := make([]vec3, n)
	for f, t := range tris {
		fn[f] = cross3(sub3(pos[t[1]], pos[t[0]]), sub3(pos[t[2]], pos[t[0]]))
		fu[f], _ = unit3(fn[f])
		for _, v := range t {
			own[v] = add3(own[v], fn[f])
		}
	}
	type wkey [3]int64
	weld := map[wkey][]int{}
	keyOf := func(p vec3) wkey {
		return wkey{int64(math.Round(p[0] * 1e5)), int64(math.Round(p[1] * 1e5)), int64(math.Round(p[2] * 1e5))}
	}
	for f, t := range tris {
		for _, v := range t {
			k := keyOf(pos[v])
			weld[k] = append(weld[k], f)
		}
	}
	cosLimit := math.Cos(smoothAngleDeg * math.Pi / 180)
	out := make([]vec3, n)
	for v := 0; v < n; v++ {
		o, ok := unit3(own[v])
		if !ok {
			out[v] = vec3{0, 0, 1}
			continue
		}
		var s vec3
		seen := map[int]bool{}
		for _, f := range weld[keyOf(pos[v])] {
			if seen[f] {
				continue
			}
			seen[f] = true
			if dot3(fu[f], o) >= cosLimit {
				s = add3(s, fn[f])
			}
		}
		if u, ok := unit3(s); ok {
			out[v] = u
		} else {
			out[v] = o
		}
	}
	return out
}

// tangentsFromUV: per-triangle dP/du, made perpendicular to the normal; the
// handedness is +1 when dP/dv points along normal x tangent (the game's
// convention, checked against stock meshes).
func tangentsFromUV(pos []vec3, uv [][2]float64, nrm []vec3, tris [][3]int) ([]vec3, []float64) {
	n := len(pos)
	T := make([]vec3, n)
	B := make([]vec3, n)
	for _, t := range tris {
		e1, e2 := sub3(pos[t[1]], pos[t[0]]), sub3(pos[t[2]], pos[t[0]])
		d1 := [2]float64{uv[t[1]][0] - uv[t[0]][0], uv[t[1]][1] - uv[t[0]][1]}
		d2 := [2]float64{uv[t[2]][0] - uv[t[0]][0], uv[t[2]][1] - uv[t[0]][1]}
		r := d1[0]*d2[1] - d2[0]*d1[1]
		if math.Abs(r) < 1e-12 {
			continue
		}
		r = 1 / r
		tt := scale3(sub3(scale3(e1, d2[1]), scale3(e2, d1[1])), r)
		bb := scale3(sub3(scale3(e2, d1[0]), scale3(e1, d2[0])), r)
		for _, v := range t {
			T[v] = add3(T[v], tt)
			B[v] = add3(B[v], bb)
		}
	}
	tan := make([]vec3, n)
	hand := make([]float64, n)
	for v := 0; v < n; v++ {
		nv := nrm[v]
		t := sub3(T[v], scale3(nv, dot3(T[v], nv)))
		u, ok := unit3(t)
		if math.Sqrt(dot3(t, t)) < 1e-9 {
			ok = false
		}
		if !ok {
			ref := vec3{1, 0, 0}
			if math.Abs(nv[0]) >= 0.9 {
				ref = vec3{0, 1, 0}
			}
			u, _ = unit3(cross3(nv, ref))
		}
		tan[v] = u
		hand[v] = 1
		if dot3(cross3(nv, u), B[v]) < 0 {
			hand[v] = -1
		}
	}
	return tan, hand
}
