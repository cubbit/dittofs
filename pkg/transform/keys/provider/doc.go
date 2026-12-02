// Package provider is the material provider of one store configuration (RFC 5
// §3.1, Appendix B.1 and B.2): its custody holds the configuration's master
// keys, the key file's and its retired ones, or a KMIP key service that wraps
// and unwraps for it, and it keeps every namespace key as a key record in the
// metadata store, every wrapped one under the master key its record names. It
// reaches the metadata store only through KeyRecords, the view it declares,
// which the store implements without importing this package.
package provider
