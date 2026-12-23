# Epic 1: Interfaces
**Sources:** [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) §2.5, §2.6, §7.2, §8, §10, §11.0; [RFC 6](../docs/internals/rfcs/rfc-6-block-metadata.md) §10.1; [RFC 3](../docs/internals/rfcs/rfc-3-syncer.md) §1.3, §2.8, §2.10; [RFC 4](../docs/internals/rfcs/rfc-4-remote-tier.md) §4.1, §4.11, §4.13; [RFC 5](../docs/internals/rfcs/rfc-5-transforms.md) §3.1, Appendix B.1–B.2; [RFC 13](../docs/internals/rfcs/rfc-13-configuration.md) Appendix B, §10 item 6; [RFC 16](../docs/internals/rfcs/rfc-16-metadata-store.md) §4.2; [RFC 25](../docs/internals/rfcs/rfc-25-observability.md) §2.1, §2.9; [RFC 27](../docs/internals/rfcs/rfc-27-namespace-migration.md) §2.1; [RFC 0](../docs/internals/rfcs/rfc-0-data-lifecycle.md) §1.2; plan §1.3, §4.2 D1–D7, §5 Epic 1.
**Track:** the team.
**Epic 1 estimate: 4 subtasks, 7 man-days.**
**Depends on:** nothing.
**Blocks:** **S1** and epics E2–E11, which build on the frozen surface and stubs.
## 1. Goal
Epic 1 freezes RFC 9 §8's surface and shared contract types with compiling stub bodies behind final signatures, and the import walk.
**At the end of the epic:**
- RFC 9 §8 and plan §1.3's surface compiles with stubs (T1.1–T1.3);
- `gc.Blocks` is the composite RFC 9 §8 declares over `entity` types (T1.2);
- `internal/gc/arch_test.go` enforces the allow-list; the S1 review agrees the signatures (T1.4).
### 1.1 In scope
Plan §1.3's surface, D1/D3/D4 contract additions with stubs, updated surface tests, `internal/gc/arch_test.go`, and the S1 review.
### 1.2 Out of scope
- Service behaviour, metadata methods/codecs and seam implementations: E5, E6, E7, E3, E4, E8, E9.
- `gctest` and model: E2; node wiring/settings/CLI: E10; benchmarks, scale and soak: E11.
### 1.3 Names used here
- **E1**, this epic: interfaces; **S1**, interfaces frozen: the end of this epic.
- **E2**, test foundations; **E3, E4**, block metadata: block life; walks, compaction, audit and rebuilds; **E5**, GC lifecycle/deleter/recheck/claim/drain.
- **E6**, compactor; **E7**, collection and audit; **E8**, remote/syncer/scheduler seams; **E9**, transforms retirement; **E10**, node composition; **E11**, E2E green.
## 2. How the general rules apply
The rules are those of [RFC 9's plan §1.5](rfc-9-gc-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, independent unit tests ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | surface/compile witnesses; no test double; no stub answer asserted |
| rule 2, fuzz tests where relevant | T1.1 | `ClaimRecord` encode/decode has a fuzz target (no panic, bounds, round-trip); seeds run in `unit`; target registered in `test/suites.yaml`'s nightly `fuzz` suite and `test/fuzz-weekly/tests.txt` with owner; T1.1 splits the `fuzz` cell or `fuzz-weekly` owner shard when adding it overflows the limit |
| rule 3, observability follows RFC 25 | T1.1, T1.2 | RFC 9 §10 names in the surface; recording is E5–E7's |
| rule 4, profiling | none | no executable path or benchmark; stubs start no goroutine |
| rule 5, public interface and internals ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | T1.1–T1.4 | pins assert names/signatures; import walk checks package boundary |
| rule 6, known failures shrink | none | no suite row or `known.yaml` |
| rule 7, v2 ignores v1 and imports only contracts | T1.4 | `arch_test.go` enforces the allow-list; no v1 package touched |
| rule 8, real dependencies for properties of those dependencies | none | declarations only; E2 and E3–E9 bring dependencies |
| rule 9, code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T1.1–T1.3 | `decision:` markers for §4's D1–D3 at types/stubs |
| rule 10, a test must be able to fail | T1.1–T1.4 | planted surface change or forbidden-import fixture fails |
| rule 11, a symbol is exported only if the RFC's interface uses it | T1.1–T1.3 | only RFC 9 §8 and plan §1.3 names exported; helpers unexported |
| rule 12, each subtask creates only what it declares | all | only this epic's stub bodies are exempt; no empty package or callerless helper |
## 3. Requirements and invariants
Every binding obligation the sources place on this surface, compressed to the declaration it fixes.
**Surface and shared types**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | `internal/gc` declares `Deps`, `New`, `Start`, `Drain`, `Close`, `Conditions`, `Add`, `Remove`, `Claim`, `AcceptCopy`, `Forget`, `View`, `Claimant`, `ClaimState` constants | MUST | RFC 9 §2.5, §8; plan §1.3 | T1.1 |
| R2 | `Settings` has exactly RFC 9 §8's six fields, matching RFC 13 Appendix B; fixed constants are not settings | MUST | RFC 9 §8; RFC 13 App. B, §10 item 6; plan §4.2 D7 | T1.1 |
| R3 | `Metrics` sink is declared, `internal/gc` imports no `pkg/metrics`; recording is E5–E7's | MUST | RFC 9 §8; RFC 25 §2.9; plan §4.2 D2 | T1.1, T1.4 |
| R4 | `entity` declares the shared types/errors, `Intent` alias, `ClaimRecord` fields and its encode/decode; undecodable claim bytes return an error (`Claim` answers unread; `Recheck` puts nothing and records `passed` false; retry, no delete, no rewrite); `BlockName`, `ChunkHash`, `NamespaceID` reused | MUST | plan §1.3, §4.2 D1/D4; RFC 9 §2.5, §8; RFC 6 §10.1; RFC 27 §2.1 | T1.1 |
| R5 | `Blocks` has five unexported sub-interfaces with RFC 9 §8's methods, including `DrainRecords`/`FinishDrain`; metadata's own calls stay on `metadata.Blocks`; compactor view has `Retiring`/`ClearRetiring` | MUST | RFC 9 §8; RFC 6 §10.1; plan §4.2 D1/D5 | T1.2 |
**Contracts, imports and freeze**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R6 | `Remote` declares RFC 9 §8's `Delete`, `List`, `DeleteVersions`, `Settings`, `RecheckSetting`, `VersionsPage`, `GetControl`, `PutControl`, `DeleteControl` | MUST | RFC 9 §8; RFC 4 §4.1 | T1.3 |
| R7 | `Syncer`/`Flow`/`Keys` declare `OpenFlow`, `SetDrift`, `Fetch`, `Upload`, `Small`, `Close`, `Repair`, `Remove`, `RemoveAll` | MUST | RFC 9 §8; RFC 3 §1.3 | T1.3 |
| R8 | `pkg/remote` adds `Setting`, `VersionMarker`, `RoleRepair` (next role) and five `Store` calls; stubs in memory/s3; surface tests updated | MUST | RFC 4 §4.1, §4.13; plan §1.3, §4.2 D3 | T1.3 |
| R9 | `pkg/syncer` adds `Flow.Small`, `SetDrift`, `ErrDrift`, 30 s/256 KiB fixed values; pool stubs; surface tests updated | MUST | RFC 3 §1.3, §2.8, §2.10; plan §4.2 D3 | T1.3 |
| R10 | `pkg/transform/keys` adds `Provider.Remove`, `RemoveAll`, `Repair`, `ErrMaterialInUse`; provider/keystest stubs; surface tests updated | MUST | RFC 5 §3.1, App. B.1–B.2; plan §4.2 D3 | T1.3 |
| R11 | `internal/gc/arch_test.go` allows only RFC 9 §11.0's production imports, refuses `pkg/metrics`, `pkg/metadata`, `pkg/engine`, `internal/node` and implementations; tests may compose | MUST NOT | RFC 9 §11.0; RFC 0 §1.2; plan §1.5 rule 7 | T1.4 |
| R12 | Plan §1.3 symbols build with stub bodies only; no extra exports; S1 review agrees | MUST | plan §1.3, §5 Epic 1, rules 11–12 | T1.1, T1.2, T1.3, T1.4 |
R12 is enforced by the build, surface tests and the S1 review record.
## 4. Decisions this epic takes
- **D1, view types in `pkg/metadata/entity`, structural `gc.Blocks`** (plan §4.2 D1): no new contract package. Prior art: `pkg/engine/deps.go`, in repo. `decision:` at `internal/gc/deps.go`.
- **D2, deferred signatures freeze behind stubs; `RoleRepair` next role; `Provider.Repair` per plan §4.2 D3** (RFC 4 §4.13): E8/E9 replace bodies. Prior art: none found. `decision:` at each stub.
- **D3, claim contract, codec and view** (plan §4.2 D4; RFC 27 §2.1): `ClaimRecord` fields, encode/decode and fuzz target in `entity`; `Claimant`/`Scoped` on `View`; undecodable bytes are unread. Prior art: RFC 27 §2.1; engine views over `entity` (`pkg/engine/deps.go`). `decision:` at `ClaimRecord`.
## 5. Target tree
```text
internal/gc/          T1.1 gc.go, metrics.go; T1.2 deps.go; T1.4 arch_test.go
pkg/metadata/entity/  T1.1 gc.go, claim.go (types, ClaimRecord codec), claim_fuzz_test.go
pkg/remote/           T1.3 remote.go, store.go additions; memory/s3 stubs; arch_test.go
pkg/syncer/           T1.3 syncer.go additions; pool stubs; surface_test.go
pkg/transform/keys/   T1.3 keys.go additions; provider/keystest stubs; transformtest
```
## 6. Subtasks
### T1.1 Core GC surface and shared entity types
**Subtask T1.1 estimate: 2.25 man-days.**
- **Track:** the team. **Depends on:** none. **Covers:** R1–R4, R12. **Deliverables:** `gc.go`, `metrics.go`, `entity/{gc,claim}.go` and claim fuzz target per plan §1.3 (D1–D4), registered in `test/suites.yaml` and `test/fuzz-weekly/tests.txt` (splitting its fuzz cell or weekly shard if full); consumed by T1.2–T1.4, E2–E11, E5 `Claim`, E10 first claim. **Acceptance criteria:** plan §1.3 symbols compile; exact field sets; RFC 27 §2.1 fields; claim round-trip and undecodable error. **Tests:** field-set and alias witnesses (catches added setting/missing alias); claim round-trip/bounds and fuzz seed; no double. **Rules:** rules 1, 2, 3, 9, 11.
### T1.2 `Blocks` view and its five sub-interfaces
**Subtask T1.2 estimate: 1.5 man-days.**
- **Track:** the team. **Depends on:** T1.1. **Covers:** R5, R12. **Deliverables:** `internal/gc/deps.go`: `Blocks` composite and five unexported sub-interfaces per RFC 9 §8, including `DrainRecords`/`FinishDrain`; consumed by E3–E7, E2. **Acceptance criteria:** exact RFC 9 §8 method set; metadata's own calls outside it. **Tests:** compile witness and method-set check (catches missing/extra method); `metadata.Blocks` satisfaction left for E3/E4. **Rules:** rules 1, 5, 11, 12.
### T1.3 Deferred component contracts and stubs
**Subtask T1.3 estimate: 2.5 man-days.**
- **Track:** the team. **Depends on:** T1.1. **Covers:** R6–R10, R12. **Deliverables:** RFC 9 §8's `Remote`/`Syncer`/`Flow`/`Keys`; D3 additions and stubs in `pkg/remote`, `pkg/syncer`, `pkg/transform/keys`; updated surface tests; consumed by E8/E9. **Acceptance criteria:** RFC 4 §4.1/§4.13, RFC 3 §1.3/§2.10, RFC 5 §3.1/App. B.1–B.2 signatures; `RoleRepair.String()` is `"repair"`. **Tests:** updated `arch_test.go`/`surface_test.go` planted-change tests; concrete compile assertions; role test. No double. **Rules:** rules 1, 5, 9, 11, 12.
### T1.4 Import walk and S1 review
**Subtask T1.4 estimate: 0.75 man-days.**
- **Track:** the team. **Depends on:** T1.2, T1.3. **Covers:** R3, R11, R12. **Deliverables:** `internal/gc/arch_test.go` per RFC 9 §11.0; planted forbidden-import fixtures; all packages build; S1 review record. **Acceptance criteria:** allow-list passes; `pkg/metrics`, `pkg/metadata`, `pkg/engine`, `internal/node`, implementations rejected; tests may compose; S1 agrees. **Tests:** real import walk plus planted `pkg/metadata`/`pkg/metrics` cases (catches permissive allow-list); no double. **Rules:** rules 1, 7, 10, 12.
## 7. Order of work
```mermaid
flowchart TD
  T1_1["T1.1 Core GC surface and entity types"] --> T1_2["T1.2 Blocks view"]
  T1_1 --> T1_3["T1.3 Deferred component contracts"]
  T1_2 --> T1_4["T1.4 Import walk and S1 review"]
  T1_3 --> T1_4 --> S1(["S1 interfaces frozen"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```
## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T1.1, T1.2 | 3.75 | — | core surface, entity types and `Blocks` view |
| 2 | T1.3, T1.4 | 3.25 | PR 1 | contract stubs, import walk and S1 review |
A suggestion only: one pull request per subtask works as well.
## 9. Open points
- RFC 5 §3.1 lacks `Provider.Repair`; T1.3 freezes `Provider.Repair(ctx, ns entity.NamespaceID) error` per plan §4.2 D3 and E8/E9 confirm at S1.
- `ClaimRecord`'s wire encoding is not in RFC 27 §2.1; T1.1 defines encode/decode and its fuzz target; undecodable bytes are unread (retry; no delete); `Recheck` puts nothing and records `passed` false. E5 `Claim`/`Recheck` and E10 first claim consume it (plan §4.2 D4).
- Subtask estimates keep the plan's totals; sizing is settled at issue creation (plan §1.5).
