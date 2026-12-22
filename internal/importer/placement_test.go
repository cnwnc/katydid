package importer

import (
	"reflect"
	"testing"

	"doppel.moe/katydid/internal/policy"
	"doppel.moe/katydid/internal/sidecar"
)

func defaultTestPolicy() policy.Policy {
	return policy.Default().Policies["default"]
}

func TestPlanAlbumDirsCanonical(t *testing.T) {
	pol := defaultTestPolicy()
	tests := []struct {
		name  string
		plan  filingPlan
		album string
		year  int
		want  string
	}{
		{
			name:  "artist",
			plan:  filingPlan{Kind: filingArtist, Artist: filingArtistRef{Name: "Aphex Twin"}},
			album: "Drukqs",
			year:  2001,
			want:  "Aphex Twin/2001 - Drukqs",
		},
		{
			name:  "collaboration",
			plan:  filingPlan{Kind: filingCollaboration, Artist: filingArtistRef{Name: "A & B"}},
			album: "supercell",
			year:  2008,
			want:  "[katydid] Plural/[katydid] Collaborations/2008 - supercell",
		},
		{
			name:  "multiple",
			plan:  filingPlan{Kind: filingMultiple},
			album: "supercell",
			year:  2008,
			want:  "[katydid] Plural/[katydid] Multiple Artists/2008 - supercell",
		},
		{
			name:  "various",
			plan:  filingPlan{Kind: filingVarious},
			album: "supercell",
			year:  2008,
			want:  "[katydid] Plural/[katydid] Various Artists/2008 - supercell",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, aliases, err := planAlbumDirs(pol, tt.plan, tt.album, tt.year)
			if err != nil {
				t.Fatalf("planAlbumDirs: %v", err)
			}
			if got != tt.want {
				t.Errorf("canonical = %q, want %q", got, tt.want)
			}
			if len(aliases) != 0 {
				t.Errorf("aliases = %+v, want none", aliases)
			}
		})
	}
}

func TestPlanAlbumDirsAliases(t *testing.T) {
	pol := defaultTestPolicy()
	plan := filingPlan{
		Kind: filingArtist,
		Artist: filingArtistRef{
			ID:   "artist-supercell",
			Name: "supercell",
		},
		Aliases: []filingArtistRef{
			{ID: "artist-miku", Name: "初音ミク"},
			{ID: "artist-miku", Name: "初音ミク"},
			{ID: "artist-ryo", Name: "ryo"},
		},
	}
	canonical, aliases, err := planAlbumDirs(pol, plan, "supercell", 2008)
	if err != nil {
		t.Fatalf("planAlbumDirs: %v", err)
	}
	if canonical != "supercell/2008 - supercell" {
		t.Errorf("canonical = %q", canonical)
	}
	want := []sidecar.Alias{
		{ArtistID: "artist-miku", ArtistName: "初音ミク", Path: "初音ミク/[katydid] 2008 - supercell", Target: "../supercell/2008 - supercell"},
		{ArtistID: "artist-ryo", ArtistName: "ryo", Path: "ryo/[katydid] 2008 - supercell", Target: "../supercell/2008 - supercell"},
	}
	if !reflect.DeepEqual(aliases, want) {
		t.Errorf("aliases = %+v, want %+v", aliases, want)
	}
}

func TestPlanAlbumDirsPreservesDistinctAliasIdentities(t *testing.T) {
	pol := defaultTestPolicy()
	plan := filingPlan{
		Kind:   filingArtist,
		Artist: filingArtistRef{ID: "artist-supercell", Name: "supercell"},
		Aliases: []filingArtistRef{
			{ID: "artist-miku", Name: "Miku"},
			{ID: "artist-miku", Name: "Miku"},
			{ID: "artist-other", Name: "Miku"},
		},
	}
	canonical, aliases, err := planAlbumDirs(pol, plan, "supercell", 2008)
	if err != nil {
		t.Fatalf("planAlbumDirs: %v", err)
	}
	if canonical != "supercell/2008 - supercell" {
		t.Errorf("canonical = %q", canonical)
	}
	want := []sidecar.Alias{
		{ArtistID: "artist-miku", ArtistName: "Miku", Path: "Miku/[katydid] 2008 - supercell", Target: "../supercell/2008 - supercell"},
		{ArtistID: "artist-other", ArtistName: "Miku", Path: "Miku/[katydid] 2008 - supercell", Target: "../supercell/2008 - supercell"},
	}
	if !reflect.DeepEqual(aliases, want) {
		t.Errorf("aliases = %+v, want %+v", aliases, want)
	}
}

func TestPlanAlbumDirsOmitsCanonicalAlias(t *testing.T) {
	pol := policy.Policy{Dir: "{albumartist}"}
	plan := filingPlan{
		Kind:    filingArtist,
		Artist:  filingArtistRef{ID: "canonical-id", Name: "[katydid] Same"},
		Aliases: []filingArtistRef{{ID: "alias-id", Name: "Same"}},
	}
	canonical, aliases, err := planAlbumDirs(pol, plan, "Album", 2008)
	if err != nil {
		t.Fatalf("planAlbumDirs: %v", err)
	}
	if canonical != "[katydid] Same" {
		t.Errorf("canonical = %q", canonical)
	}
	if len(aliases) != 0 {
		t.Errorf("aliases = %+v, want none", aliases)
	}
}

func TestRelativeAliasTarget(t *testing.T) {
	tests := []struct {
		name      string
		canonical string
		alias     string
		want      string
	}{
		{
			name:      "artist alias",
			canonical: "supercell/2008 - supercell",
			alias:     "初音ミク/[katydid] 2008 - supercell",
			want:      "../supercell/2008 - supercell",
		},
		{
			name:      "collective namespace",
			canonical: "[katydid] Plural/[katydid] Collaborations/2008 - supercell",
			alias:     "初音ミク/[katydid] 2008 - supercell",
			want:      "../[katydid] Plural/[katydid] Collaborations/2008 - supercell",
		},
		{
			name:      "same directory",
			canonical: "artist/canonical album",
			alias:     "artist/[katydid] alias album",
			want:      "canonical album",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := relativeAliasTarget(tt.canonical, tt.alias)
			if err != nil {
				t.Fatalf("relativeAliasTarget: %v", err)
			}
			if got != tt.want {
				t.Errorf("target = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSafeLibraryPath(t *testing.T) {
	root := "/srv/library"
	valid := []struct {
		rel  string
		want string
	}{
		{rel: "Artist/2008 - Album", want: "/srv/library/Artist/2008 - Album"},
		{rel: "./Artist/../Album", want: "/srv/library/Album"},
	}
	for _, tt := range valid {
		got, err := safeLibraryPath(root, tt.rel)
		if err != nil {
			t.Errorf("safeLibraryPath(%q): %v", tt.rel, err)
			continue
		}
		if got != tt.want {
			t.Errorf("safeLibraryPath(%q) = %q, want %q", tt.rel, got, tt.want)
		}
	}

	invalid := []string{
		"",
		"/etc/passwd",
		".",
		"./",
		"..",
		"../escape",
		"a/..",
		"a/../..",
		"a/../../escape",
	}
	for _, rel := range invalid {
		if got, err := safeLibraryPath(root, rel); err == nil {
			t.Errorf("safeLibraryPath(%q) = %q, want error", rel, got)
		}
	}
}
