package main

import (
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
