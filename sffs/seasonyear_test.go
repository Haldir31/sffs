package main

import "testing"

func TestSeasonFor(t *testing.T) {
	// Zone interdite : saisons TMDB par année civile, releases « S2025E13 ».
	info := &tvInfo{Seasons: map[int]int{32: 2, 33: 29, 34: 21}, SeasonYears: map[int]int{32: 2024, 33: 2025, 34: 2026}}
	for _, c := range []struct {
		s, e, want int
		ok         bool
	}{
		{33, 13, 33, true},   // numérotation TMDB : inchangée
		{2025, 29, 33, true}, // année -> saison diffusée cette année-là
		{2026, 3, 34, true},  //
		{2024, 13, 0, false}, // la saison 32 n'a que 2 épisodes : écarté
		{2023, 1, 0, false},  // aucune saison cette année-là
		{2025, 0, 33, true},  // pack de la saison
		{5, 40, 5, true},     // saison ordinaire : pas de contrôle ici
	} {
		got, ok := info.seasonFor(c.s, c.e)
		if got != c.want || ok != c.ok {
			t.Errorf("seasonFor(%d, %d) = %d, %v ; attendu %d, %v", c.s, c.e, got, ok, c.want, c.ok)
		}
	}
	// Deux saisons la même année : ambigu, écarté.
	amb := &tvInfo{Seasons: map[int]int{1: 10, 2: 10}, SeasonYears: map[int]int{1: 2020, 2: 2020}}
	if _, ok := amb.seasonFor(2020, 1); ok {
		t.Error("saison-année ambiguë retenue")
	}
	// La source garde son numéro pour retrouver le fichier.
	v := &version{season: 2026, episode: 3}
	v.renumber(34)
	if v.season != 34 || v.sourceSeason() != 2026 {
		t.Errorf("renumber: saison %d, source %d", v.season, v.sourceSeason())
	}
}
