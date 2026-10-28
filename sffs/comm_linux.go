package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// procComm : nom court du processus pid (comme ps -o comm).
func procComm(pid uint32) (string, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func platformMountOptions() []string { return nil }

// notifyContent invalide les attributs et le contenu du fichier dans le noyau, avant de répondre à
// la requête en cours : la lecture qui suit voit déjà la bonne taille.
func notifyContent(f *fileNode) { f.NotifyContent(0, 0) }

// procCPUSeconds : temps CPU (utilisateur + système) consommé par le processus.
func procCPUSeconds() float64 {
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return 0
	}
	// Les champs suivent le nom du programme, entre parenthèses (qui peut contenir des espaces).
	i := strings.LastIndexByte(string(b), ')')
	if i < 0 {
		return 0
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 13 {
		return 0
	}
	u, _ := strconv.ParseFloat(f[11], 64) // utime (14e champ)
	k, _ := strconv.ParseFloat(f[12], 64) // stime
	return (u + k) / 100                  // USER_HZ = 100 sous Linux
}

// procStatus : mémoire résidente (octets) et nombre de threads.
func procStatus() (rss uint64, threads int) {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "VmRSS:":
			kb, _ := strconv.ParseUint(f[1], 10, 64)
			rss = kb << 10
		case "Threads:":
			threads, _ = strconv.Atoi(f[1])
		}
	}
	return rss, threads
}
