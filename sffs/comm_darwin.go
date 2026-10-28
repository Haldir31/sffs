package main

import (
	"runtime"
	"runtime/metrics"

	"golang.org/x/sys/unix"
)

// procComm : nom court du processus pid (p_comm du noyau, 16 caractères au plus comme sous Linux).
func procComm(pid uint32) (string, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", int(pid))
	if err != nil {
		return "", err
	}
	return unix.ByteSliceToString(kp.Proc.P_comm[:]), nil
}

// platformMountOptions : options macFUSE. Pas de fichiers ._* ni d'attributs com.apple.* (le Finder
// et Spotlight les demanderaient à chaque dossier), et un nom de volume lisible.
func platformMountOptions() []string {
	return []string{"noappledouble", "noapplexattr", "volname=sffs"}
}

// notifyContent : sous macFUSE, une notification envoyée pendant qu'une requête sur le même fichier
// attend sa réponse (getxattr user.sf.arm/cached) bloque les deux pour toujours. Elle part donc
// après la réponse ; la taille corrigée est visible quelques millisecondes plus tard.
func notifyContent(f *fileNode) { go f.NotifyContent(0, 0) }

// procCPUSeconds : temps CPU (utilisateur + système) consommé par le processus.
func procCPUSeconds() float64 {
	var ru unix.Rusage
	if unix.Getrusage(unix.RUSAGE_SELF, &ru) != nil {
		return 0
	}
	return float64(ru.Utime.Nano()+ru.Stime.Nano()) / 1e9
}

// procStatus : mémoire résidente et nombre de threads. Pas de /proc sous macOS : mémoire tenue
// par le runtime Go (hors pages rendues au système) et threads créés par le runtime.
func procStatus() (rss uint64, threads int) {
	s := []metrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
	metrics.Read(s)
	rss = s[0].Value.Uint64() - s[1].Value.Uint64()
	threads, _ = runtime.ThreadCreateProfile(nil)
	return rss, threads
}
