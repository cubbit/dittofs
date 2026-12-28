package seeded

func authorize(f interface{ Authorize() error }) error { return f.Authorize() }

func authorizeLockFlags(f interface{ AuthorizeLockFlags() error }) error {
	return f.AuthorizeLockFlags()
}

func authorizeOpened(f interface{ AuthorizeOpened() error }) error { return f.AuthorizeOpened() }

func authorizeUnlink(f interface{ AuthorizeUnlink() error }) error { return f.AuthorizeUnlink() }

func granted(f interface{ Granted() error }) error { return f.Granted() }
