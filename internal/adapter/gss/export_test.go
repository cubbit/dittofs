package gss

// KerberosContextWithRand is KerberosContext with its confounders drawn from
// a source the test seeds.
var KerberosContextWithRand = kerberosContext

// EncodeChallenge is a CHALLENGE built from the names and time a test picks.
var EncodeChallenge = encodeChallenge

// CapturedToken is the end of a captured SESSION_SETUP's security buffer.
var CapturedToken = capturedToken

// Unhex is the bytes a constant spells in hex.
var Unhex = unhex
