package seeded

func authorize(f interface{ Authorize() error }) error { return f.Authorize() }

func authorizeOpened(f interface{ AuthorizeOpened() error }) error { return f.AuthorizeOpened() }

func granted(f interface{ Granted() error }) error { return f.Granted() }
