package idmap

import (
	"strconv"
	"testing"
)

// FuzzMurmur3Reference holds Murmur3 to murmur3Ref, an independent
// transcription of the C source, on any input and seed. It also never panics,
// and for one input two different seeds give two different hashes: the hash is
// a bijection of the seed, since every step it takes is invertible.
func FuzzMurmur3Reference(f *testing.F) {
	for n := range 2 * murmur3Width {
		f.Add(make([]byte, n), uint32(0), uint32(1))
	}
	f.Add([]byte("S-1-5-21-123-456-789"), uint32(sssdSeed), uint32(0))
	f.Add([]byte("S-1-5-21-123-456-789-2000000"), uint32(sssdSeed), ^uint32(0))
	f.Fuzz(func(t *testing.T, data []byte, seed, other uint32) {
		got, want := Murmur3(data, seed), murmur3Ref(data, seed)
		if got != want {
			t.Fatalf("Murmur3(%x, %#x) = %#x, want %#x", data, seed, got, want)
		}
		if seed != other && Murmur3(data, other) == got {
			t.Fatalf("Murmur3(%x) gives %#x under both seed %#x and seed %#x, want different hashes", data, got, seed, other)
		}
	})
}

// FuzzDomainRID holds DomainRID and CanonicalSID to each other on any text:
// neither panics; a domain DomainRID returns is canonical and, with "-" and
// the RID, is the input again; and a canonical domain followed by "-" and any
// RID splits back into that domain and RID.
func FuzzDomainRID(f *testing.F) {
	f.Add("S-1-5-21-123-456-789-1107", uint32(1107))
	f.Add("S-1-5-21-123-456-789", uint32(0))
	f.Add("S-1-5-21-4294967295-1-2", ^uint32(0))
	f.Add("S-1-5-21-0123-456-789", uint32(5))
	f.Add("S-1-4294967301-21-1-2-3-1107", uint32(1))
	f.Add("S-1-5-32-544", uint32(2))
	f.Add("S-1-5-21-0-0-0-00", uint32(0))
	f.Fuzz(func(t *testing.T, s string, rid uint32) {
		if domain, r, ok := DomainRID(s); ok {
			if !CanonicalSID(domain) {
				t.Fatalf("DomainRID(%q) domain %q: CanonicalSID = false, want true", s, domain)
			}
			if back := domain + "-" + strconv.FormatUint(uint64(r), 10); back != s {
				t.Fatalf("DomainRID(%q) = %q, %d, which joins to %q, want the input", s, domain, r, back)
			}
		}
		if CanonicalSID(s) {
			full := s + "-" + strconv.FormatUint(uint64(rid), 10)
			if domain, r, ok := DomainRID(full); !ok || domain != s || r != rid {
				t.Fatalf("DomainRID(%q) = %q, %d, %v, want %q, %d, true", full, domain, r, ok, s, rid)
			}
		}
	})
}
