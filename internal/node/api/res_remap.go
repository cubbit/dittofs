package api

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// prepareRemap is remap-ids' pre-write step: check, true or false, starts
// the dry run, and after, a principal as "kind:id" that only a dry run
// takes, the principal it lists after, both recorded as the operation's
// params; a run without If-Match is refused 428, and any is refused 503
// while the node holds no identity service to drive it.
func prepareRemap(ctx context.Context, rq request[none]) (opStart, error) {
	var p apiv1.RemapIDsParams
	if v := rq.Query.Get("check"); v != "" {
		var err error
		if p.Check, err = strconv.ParseBool(v); err != nil {
			return opStart{}, &fieldError{field: "check", detail: "true or false"}
		}
	}
	if p.After = rq.Query.Get("after"); p.After != "" {
		if !p.Check {
			return opStart{}, &fieldError{field: "after", detail: "only a dry run, check=true, lists after a principal"}
		}
		if _, err := entity.ParsePrincipal(p.After); err != nil {
			return opStart{}, &fieldError{field: "after", detail: "a principal as kind:id, as a report's last names it"}
		}
	}
	if !p.Check && !rq.matched {
		return opStart{}, &refusal{code: apiv1.CodePreconditionRequired, detail: "a run carries If-Match: the identity.id_source ETag its dry run reported"}
	}
	st, err := identityDrives(ctx, rq)
	if err != nil {
		return st, err
	}
	st.params, err = json.Marshal(p)
	return st, err
}

// idSourceTag is the tag of the installation's identity.id_source, read
// tracked, 0 while no row sets it: the ETag a dry run reports, which a run
// takes in If-Match.
func idSourceTag(tx entity.ControlPlaneTx) (uint64, error) {
	row, _, err := tx.Setting(entity.SettingScope{Kind: entity.ScopeInstallation}, identity.IDSourceSetting)
	return row.Generation, err
}
