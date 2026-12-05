package rpcbind

// SetPrograms has s register MOUNT, NLM and NSM under the program numbers
// mount, nlm and nsm, at their own versions, so a test syncs under numbers no
// host's service uses and never touches a real mapping.
func SetPrograms(s *Sidecar, mount, nlm, nsm uint32) {
	s.programs = []program{
		{service: "mount", prog: mount, vers: defaultPrograms[0].vers},
		{service: "nlm", prog: nlm, vers: defaultPrograms[1].vers},
		{service: "nsm", prog: nsm, vers: defaultPrograms[2].vers},
	}
}
