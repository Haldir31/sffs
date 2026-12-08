package main

import "testing"

func TestReleaseYear(t *testing.T) {
	for name, want := range map[string]int{
		"La.Petite.Maison.dans.la.Prairie.2026.S01.MULTi.VFF.1080p.WEB": 2026,
		"Little.House.On.The.Prairie.(La.Petite.Maison).1974.S01E00":    1974,
		"Little.House.on.the.Prairie.S01.MULTi.2160p.WEB-DL":            0,
		"Star.Academy.S14E75.Quotidienne.56.2026-12-06.FRENCH.1080p":    0,
		"Show.S01E01.1080p.x264":                                        0,
	} {
		if got := releaseYear(name); got != want {
			t.Errorf("%s : %d, attendu %d", name, got, want)
		}
	}
}

func TestFixShowYears(t *testing.T) {
	infos := map[int64]*tvInfo{
		1781:   {Name: "La Petite Maison dans la prairie", Year: 1974},
		283304: {Name: "La Petite Maison dans la prairie", Year: 2026},
		5:      {Name: "Autre", Year: 2000},
		6:      {Name: "Zorro", Year: 1957},
		7:      {Name: "Zorro", Year: 2024},
		8:      {Name: "Zorro", Year: 2024},
		57243:  {Name: "Doctor Who", Year: 2005},
		239770: {Name: "Doctor Who", Year: 2024, Seasons: map[int]int{0: 5, 1: 8, 2: 8}},
		3752:   {Name: "Fort Boyard", Year: 1990, Seasons: map[int]int{30: 10}},
		211200: {Name: "Fort Boyard", Year: 2018, Seasons: map[int]int{1: 6}},
		1668:   {Name: "Friends", Year: 1994},
		4581:   {Name: "Friends", Year: 2002},
	}
	byShow := map[int64][]seriesRow{
		1781: {
			{raw: "La.Petite.Maison.Dans.La.Prairie.1974.INTEGRALE.VFF.720p", tmdb: 1781},
			{raw: "La.Petite.Maison.dans.la.Prairie.2026.S01.MULTi.1080p", tmdb: 1781},
			{raw: "Little.House.on.the.Prairie.S01E00.Pilot.FRENCH.1080p", tmdb: 1781},
		},
		283304: {{raw: "Little.House.on.the.Prairie.2026.S01E01.FRENCH.720p", tmdb: 283304}},
		5:      {{raw: "Autre.2026.S01E01", tmdb: 5}},
		6:      {{raw: "Zorro.2024.S01.FRENCH.720p", tmdb: 6}},
		57243: {
			{raw: "Doctor.Who.2023.S01.MULTI.2160p.WEBRip.DSNP-Amen", tmdb: 57243},
			{raw: "Doctor.Who.2023.S00E01.MULTI.2160p-Amen", tmdb: 57243},
			{raw: "Doctor.Who.2023.S02.MULTI.2160p.WEBRip.DSNP-Amen", tmdb: 57243},
		},
		3752: {{raw: "FORT BOYARD.2019.(SAISON.30.INTEGRALE).HDTV.H264.AAC", tmdb: 3752}},
		1668: {{raw: "Friends S08 (2001) WEB.H265 1080p", tmdb: 1668}},
	}
	alko := map[int64][]alkoRow{1781: {{filename: "Little.House.2026.S01E02.mkv", tmdb: 1781}}}
	if n := fixShowYears(infos, byShow, alko); n != 5 {
		t.Fatalf("%d releases déplacées, attendu 5", n)
	}
	if len(byShow[239770]) != 3 || len(byShow[1668]) != 1 || len(byShow[3752]) != 1 {
		t.Fatalf("Doctor Who 2024=%d (attendu 3), Friends 1994=%d (attendu 1), Fort Boyard 1990=%d (attendu 1)", len(byShow[239770]), len(byShow[1668]), len(byShow[3752]))
	}
	if len(byShow[1781]) != 2 || len(byShow[283304]) != 2 || len(byShow[5]) != 1 || len(byShow[6]) != 1 {
		t.Fatalf("répartition : 1781=%d 283304=%d 5=%d", len(byShow[1781]), len(byShow[283304]), len(byShow[5]))
	}
	if byShow[283304][1].tmdb != 283304 || len(alko[283304]) != 1 || len(alko[1781]) != 0 {
		t.Fatal("release ou fichier Alkodiques mal rattaché")
	}
}
