package organise

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// SeedMock builds a small two-"drive" pool under dataDir/mock-organise,
// shaped like the real one (backup sets spread over drives, duplicates in
// a "Mixed" folder, a macOS sidecar), and returns its root plus a sample
// plan over it. In mock mode the panel imports the plan once, so the
// Organise page can be tried end to end with real renames on throwaway
// files. An existing tree is reused, so moves survive panel restarts.
func SeedMock(dataDir string) (RootConfig, []byte, error) {
	base := filepath.Join(dataDir, "mock-organise")
	disk1, disk2 := filepath.Join(base, "disk1"), filepath.Join(base, "disk2")
	rc := RootConfig{
		Name:       "pool",
		Path:       base,
		Branches:   []string{disk1, disk2},
		Protect:    []string{"Plex", "users/ziggy/Media/Lightroom"},
		Pin:        []string{"users", "users/ziggy", "public"},
		Duplicates: "users/ziggy/_duplicates",
		Transient:  []string{"Plex/Torrents"},
		folders:    true,
	}
	if _, err := os.Stat(base); err == nil {
		return rc, nil, nil
	}

	mov := strings.Repeat("short film footage ", 4096)
	trip1 := strings.Repeat("road trip clip one ", 3000)
	trip2 := strings.Repeat("road trip clip two ", 3000)
	files := []struct {
		disk, rel, content string
	}{
		{disk1, "users/ziggy/Backups/Desktop PC (28-04-2024)/Downloads/Short Film/101_0313.MOV", mov},
		{disk1, "users/ziggy/Backups/Desktop PC (28-04-2024)/Documents/notes.txt", "desktop pc notes\n"},
		{disk2, "users/ziggy/Backups/Desktop PC (28-04-2024)/Music/track01.flac", strings.Repeat("flac ", 900)},
		{disk2, "users/ziggy/Backups/DESKTOP PC Backup (12-10-2024)/Desktop/todo.txt", "todo list\n"},
		{disk1, "users/ziggy/Backups/Macbook Pro (13-8-2026)/Pictures/IMG_0001.CR2", strings.Repeat("raw ", 2000)},
		{disk2, "users/ziggy/Backups/Macbook Pro (13-8-2026)/Desktop/plan.md", "# plan\n"},
		{disk2, "users/ziggy/Backups/Home Server (8-3-2024)/etc/fstab.txt", "UUID=... /mnt/drives/2tb-1 ext4\n"},
		{disk1, "users/ziggy/Media/~Course~/Short Film/footage/101_0313.MOV", mov},
		{disk1, "users/ziggy/Media/2022/Videos/Road Trip/GX010001.MP4", trip1},
		{disk1, "users/ziggy/Media/2022/Videos/Road Trip/GX010002.MP4", trip2},
		{disk1, "users/ziggy/Media/2022/Videos/Road Trip/._GX010002.MP4", "\x00\x05\x16\x07 AppleDouble"},
		{disk1, "users/ziggy/Media/2022/Videos/Road Trip/GX010003.MP4", strings.Repeat("road trip clip 3a ", 3000)},
		{disk2, "users/ziggy/Media/2022/Mixed/Media/Videos/Road Trip/GX010001.MP4", trip1},
		{disk2, "users/ziggy/Media/2022/Mixed/Media/Videos/Road Trip/GX010002.MP4", trip2},
		{disk2, "users/ziggy/Media/2022/Mixed/Media/Videos/Road Trip/._GX010002.MP4", "\x00\x05\x16\x07 AppleDouble"},
		// Same size as its "keeper", different bytes: the byte check refuses it.
		{disk2, "users/ziggy/Media/2022/Mixed/Media/Videos/Road Trip/GX010003.MP4", strings.Repeat("road trip clip 3b ", 3000)},
		{disk2, "users/ziggy/loose-notes.txt", "notes that were dropped in the share root\n"},
		{disk1, "users/ziggy/scratch.txt", "edited after the plan was made\n"},
		{disk1, "users/ziggy/Media/Lightroom/Catalog.lrcat", "lightroom catalogue"},
		{disk1, "Plex/Media/Films/Heat (1995)/Heat (1995).mkv", strings.Repeat("film ", 5000)},
		{disk2, "public/Old/326CANON/IMG_2012.JPG", strings.Repeat("jpg ", 800)},
	}
	when := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	for i, f := range files {
		p := filepath.Join(f.disk, filepath.FromSlash(f.rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return rc, nil, err
		}
		if err := os.WriteFile(p, []byte(f.content), 0o644); err != nil {
			return rc, nil, err
		}
		t := when.Add(time.Duration(i) * time.Hour)
		if err := os.Chtimes(p, t, t); err != nil {
			return rc, nil, err
		}
	}
	// Folders an earlier cleanup emptied: one on both drives, and one
	// holding only an empty folder (removed child first, then parent).
	for _, d := range []struct{ disk, rel string }{
		{disk1, "users/ziggy/Backups/Old Exports"},
		{disk2, "users/ziggy/Backups/Old Exports"},
		{disk2, "users/ziggy/Media/Unused/Empty"},
	} {
		if err := os.MkdirAll(filepath.Join(d.disk, filepath.FromSlash(d.rel)), 0o755); err != nil {
			return rc, nil, err
		}
	}
	// Folder times last: writing files above bumped them.
	for _, d := range []string{disk1, disk2} {
		_ = filepath.Walk(d, func(p string, fi os.FileInfo, err error) error {
			if err == nil && fi.IsDir() {
				_ = os.Chtimes(p, when, when)
			}
			return nil
		})
	}

	root := inspectRoot(rc)
	eng := &engine{root: &root}
	plan, err := mockPlan(eng)
	if err != nil {
		return rc, nil, err
	}
	// Changed after the plan was made, so the op over it refuses.
	if err := os.WriteFile(filepath.Join(disk1, "users/ziggy/scratch.txt"), []byte("edited after the plan was made, and again\n"), 0o644); err != nil {
		return rc, nil, err
	}
	data, err := json.MarshalIndent(plan, "", "  ")
	return rc, data, err
}

func mockPlan(eng *engine) (*Plan, error) {
	var fail error
	expect := func(rel string) Expect {
		idx, stats, err := eng.locate(rel)
		if err != nil || len(idx) == 0 {
			fail = fmt.Errorf("mock plan: %s missing", rel)
			return Expect{Type: "file"}
		}
		e := Expect{Type: stats[0].Type}
		shown := mergedMtime(stats) // what a planner sees through mergerfs
		e.MtimeNs = &shown
		if e.Type == "file" {
			size := stats[0].Size
			e.Size = &size
			return e
		}
		n, _ := eng.countChildren(idx, rel)
		e.Children = &n
		var total int64
		for _, bi := range idx {
			_ = filepath.Walk(eng.abs(bi, rel), func(_ string, fi os.FileInfo, err error) error {
				if err == nil && fi.Mode().IsRegular() {
					total += fi.Size()
				}
				return nil
			})
		}
		e.Bytes = &total
		return e
	}
	move := func(id, from, to, note string) Op {
		return Op{ID: id, Kind: KindMove, From: from, To: to, Expect: expect(from), Note: note}
	}
	rmdir := func(id, dir, note string) Op {
		_ = expect(dir) // it must exist
		return Op{ID: id, Kind: KindRmdir, From: dir, Expect: Expect{Type: "dir"}, Note: note}
	}
	const mixed = "users/ziggy/Media/2022/Mixed/Media/Videos/Road Trip/"
	const organised = "users/ziggy/Media/2022/Videos/Road Trip/"
	const dups = "users/ziggy/_duplicates"
	gather := func(id, name string, companion bool) Op {
		op := Op{
			ID: id, Kind: KindGather,
			From: mixed + name, To: dups + "/Media/2022/Mixed/Media/Videos/Road Trip/" + name,
			Expect: expect(mixed + name),
			Keeper: &Keeper{Path: organised + name, Expect: expect(organised + name), Verify: VerifyBytes},
			Note:   "same name, size and hash as the organised copy",
		}
		if companion {
			side := mixed + "._" + name
			op.With = []Item{{From: side, To: dups + "/Media/2022/Mixed/Media/Videos/Road Trip/._" + name, Expect: expect(side)}}
		}
		return op
	}

	p := &Plan{
		Format: Format, Version: Version,
		ID:            "mock-first-cleanup",
		Title:         "First cleanup (sample plan)",
		Root:          "pool",
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
		CreatedBy:     "mock data",
		Notes:         "A sample plan over the mock pool. Every move is a real rename on throwaway files under the panel's data folder.",
		DuplicatesDir: dups,
		Batches: []Batch{
			{
				ID: "backups-desktop-pc", Title: "Desktop PC backups → Backups/Desktop PC/<date>",
				Notes: "One rename per backup set. The 28-04-2024 set spans both drives, so it's renamed on each.",
				Ops: []Op{
					move("desktop-2024-04-28", "users/ziggy/Backups/Desktop PC (28-04-2024)", "users/ziggy/Backups/Desktop PC/2024-04-28", "mostly copies of Short Film footage"),
					move("desktop-2024-10-12", "users/ziggy/Backups/DESKTOP PC Backup (12-10-2024)", "users/ziggy/Backups/Desktop PC/2024-10-12", ""),
				},
			},
			{
				ID: "backups-other", Title: "Other backups → Backups/<device>/<date>",
				Ops: []Op{
					move("macbook-2026-08-13", "users/ziggy/Backups/Macbook Pro (13-8-2026)", "users/ziggy/Backups/MacBook Pro/2026-08-13", ""),
					move("server-2024-03-08", "users/ziggy/Backups/Home Server (8-3-2024)", "users/ziggy/Backups/Home Server/2024-03-08", ""),
				},
			},
			{
				ID: "inbox", Title: "Loose files in the share root → Inbox",
				Ops: []Op{
					move("loose-notes", "users/ziggy/loose-notes.txt", "users/ziggy/Inbox/loose-notes.txt", ""),
					move("scratch", "users/ziggy/scratch.txt", "users/ziggy/Inbox/scratch.txt", "edited after planning: refuses"),
				},
			},
			{
				ID: "dups-2022-mixed", Title: "Confirmed duplicates in Media/2022/Mixed",
				Notes: "Each copy is compared byte for byte with its keeper before it moves into _duplicates.",
				Ops: []Op{
					gather("dup-gx010001", "GX010001.MP4", false),
					gather("dup-gx010002", "GX010002.MP4", true),
					gather("dup-gx010003", "GX010003.MP4", false),
				},
			},
			{
				ID: "empty-folders", Title: "Folders an earlier cleanup emptied",
				Notes: "Each is removed only if it's still empty, children before parents. Undo recreates it.",
				Ops: []Op{
					rmdir("empty-old-exports", "users/ziggy/Backups/Old Exports", "on both drives"),
					rmdir("empty-unused-inner", "users/ziggy/Media/Unused/Empty", ""),
					rmdir("empty-unused", "users/ziggy/Media/Unused", "after the folder inside it"),
				},
			},
		},
	}
	if fail != nil {
		return nil, fail
	}
	return p, nil
}
