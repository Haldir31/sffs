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
	}
	alko := map[int64][]alkoRow{1781: {{filename: "Little.House.2026.S01E02.mkv", tmdb: 1781}}}
	if n := fixShowYears(infos, byShow, alko); n != 2 {
		t.Fatalf("%d releases déplacées, attendu 2", n)
	}
	if len(byShow[1781]) != 2 || len(byShow[283304]) != 2 || len(byShow[5]) != 1 || len(byShow[6]) != 1 {
		t.Fatalf("répartition : 1781=%d 283304=%d 5=%d", len(byShow[1781]), len(byShow[283304]), len(byShow[5]))
	}
	if byShow[283304][1].tmdb != 283304 || len(alko[283304]) != 1 || len(alko[1781]) != 0 {
		t.Fatal("release ou fichier Alkodiques mal rattaché")
	}
}
