package nfswire

import "context"

// The programs a script sends to: NFS vers 3 (RFC 1813 section 2.1) and 4
// (RFC 7531 Appendix A, NFS4_PROGRAM 100003), MOUNT vers 3 (RFC 1813
// Appendix I, program 100005).
const (
	progNFS   = 100003
	progMount = 100005
)

// The MOUNT procedures a script sends (RFC 1813 Appendix I), NULL and every
// procedure of version 3: MNT and UMNT take the mount's dirpath as an XDR
// string, EXPORT takes no argument, and DUMP reads no share.
const (
	procMnt    = 1
	procUmnt   = 3
	procExport = 5
)

// The share paths the mount-null script names: exportPath, the recipe's
// export, and absentPath, a path nothing exports, whose MNT answers
// MNT3ERR_ACCES, as knfsd answers it.
const (
	exportPath = "/nfswire"
	absentPath = "/nfswire-absent"
)

// mountNull is the negotiation area's script: the NULL of every program and
// version the wire speaks, then MOUNT's MNT of the export and of a path
// nothing exports, EXPORT and UMNT. The NULLs go NFSv4, NFSv3, MOUNT, so a
// call that goes to the wrong program or version is named in the first step
// that fails. Every call's bytes are built with the xdr writer alone, never
// the server's codec: the point of the script is that its bytes match the
// manuals, not the code.
var mountNull = script{
	name:   "mount-null",
	areas:  []string{"negotiation"},
	labels: []string{"NULL (0)", "MNT (1)", "EXPORT (5)", "UMNT (3)"},
	run:    runMountNull,
}

var _ = register(mountNull)

// runMountNull sends the mount-null script over s.
func runMountNull(ctx context.Context, s *session) error {
	// The NULLs carry no bytes (RFC 5531 section 9): procedure 0 of every
	// program and version, answered by an empty body.
	for _, null := range []struct {
		name             string
		prog, vers, proc uint32
	}{
		{"nfs4-null", progNFS, 4, procNull},
		{"nfs3-null", progNFS, 3, procNull},
		{"mount-null", progMount, 3, procNull},
	} {
		if _, err := s.call(ctx, null.name, null.prog, null.vers, null.proc, nil); err != nil {
			return err
		}
	}

	// MNT and UMNT carry the mount's dirpath as an XDR string (RFC 1813
	// section 5.5); EXPORT carries nothing.
	mounts := []struct {
		name string
		path string
	}{
		{"mount-mnt", exportPath},
		{"mount-mnt-unexported", absentPath},
	}
	for _, m := range mounts {
		var w Writer
		w.String(m.path)
		if _, err := s.call(ctx, m.name, progMount, 3, procMnt, w.Bytes()); err != nil {
			return err
		}
	}

	// EXPORT lists the exports; UMNT drops the mount the run made.
	if _, err := s.call(ctx, "mount-export", progMount, 3, procExport, nil); err != nil {
		return err
	}

	var w Writer
	w.String(exportPath)
	if _, err := s.call(ctx, "mount-umnt", progMount, 3, procUmnt, w.Bytes()); err != nil {
		return err
	}

	return nil
}
