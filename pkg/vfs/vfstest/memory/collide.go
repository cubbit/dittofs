package memory

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/metadata/kvstore/kvstoretest"
)

// CollideKey is the digest key of Colliding's share, under which the names
// CollideA and CollideB digest to one value. RFC 7 draws a share's key at
// random when the share is created, so that no client can choose names that
// collide; only a test fixes it, through the store's control plane.
var CollideKey = [entity.DigestKeyLen]byte([]byte("dittofs memory collide fixture!!"))

// CollideA and CollideB are two names whose digests under CollideKey are
// equal, so a listing of a directory holding both carries them as one
// collision chain, under one cursor. TestFindCollidingNames found them.
const (
	CollideA = "1hbkwdnb9ozax"
	CollideB = "1xz6z6rqckvdv"
)

// Colliding is New over a share whose digest key is CollideKey, so CollideA
// and CollideB collide in its directories.
func Colliding(t *testing.T) *Service {
	t.Helper()
	var faults *kvtest.FaultKV
	return over(t, kvstoretest.NewKeyedFS(t, faultKV(&faults), CollideKey), nil, faults)
}
