# RFC 18 — identity v2: implementation plan

**Scope.** [RFC 18, identity and authentication](../docs/internals/rfcs/rfc-18-identity.md), for SMB on one node:
- local NTLMv2;
- Kerberos with the PAC;
- an Active Directory directory, NETLOGON pass-through and the machine account;
- per-share resolution;
- the management API's sign-in interface (RFC 18 §8.1), which this plan builds and RFC 23's plan's
  accounts epic consumes.

Kerberos and Active Directory are required for v1 (#4053). Related RFCs, with how far each is in
scope:

- **Only the parts RFC 18 cannot work without:**
  - [RFC 16](../docs/internals/rfcs/rfc-16-metadata-store.md): the `Minter` with uid, gid and RID allocation, the
    well-known principals' fixed IDs (§2.2, §3), and a user's two secret references (A5);
  - [RFC 17](../docs/internals/rfcs/rfc-17-vfs.md) §4.9: admission's caller cache, keyed as RFC 18 §7.1 says, and
    `vfs.Deps`' `Identity`, `Auth` and `Names` (§2.3).
- **Constraints only:**
  - [RFC 13](../docs/internals/rfcs/rfc-13-configuration.md): secrets are sealed, versioned and rotated, and
    settings loaded and checked, by RFC 13's configuration-lifecycle plan (#4059, its S1 and S2, §3.2); the
    `identity.*` settings themselves, their struct, defaults and validators, are this plan's,
    each declared through #4059's `pkg/settings` by the first epic that reads it, and listed in
    the node's settings table in epic 8;
  - [RFC 23](../docs/internals/rfcs/rfc-23-control-plane.md): the node composes identity and hands it its `State`,
    the principals generation and positions come from its store epic, and the runner drives this
    plan's operations (RFC 23's plan, #4050);
  - [RFC 22](../docs/internals/rfcs/rfc-22-smb.md) and its plan (#3911): `gss` answers NEGOTIATE and CHALLENGE and
    hands RFC 18 an `NTLMAuthenticate` or an AP-REQ (RFC 18 §3.1);
  - [RFC 19](../docs/internals/rfcs/rfc-19-authorization.md): what a resolved caller may do to a file;
  - [RFC 25](../docs/internals/rfcs/rfc-25-observability.md): RFC 18 §9.2's series and conditions;
  - [RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md): the rules every epic follows.
- **Out:** [RFC 21](../docs/internals/rfcs/rfc-21-nfs.md), NFS, is v1.1.

**Not built by this plan.** The user decided to defer the following, each in §6 O2:
- the NFS side of identity: `AUTH_SYS` and `AUTH_NONE` (RFC 18 §3.2), uid and gid mapping and the
  mints a claimed uid triggers (§4.3, §5.5), NFSv4 owner strings (§4.5), `ManageGIDs`;
- OpenID Connect's `TokenVerifier` (RFC 18 §8.2).

**Tracks.** A, B and C, with no owner.

**Programme.** #3119, route B, on `feat/storage-v2`, and the v1.0 MVP issue #4053. RFC 22's plan
(#3911, its §6.2 item 1) and RFC 20's plan (its risk 10) name the authenticator as having no owner;
this plan is that owner. Roadmap epic #4078.

**Divergence from the planning skill.** There is no test-foundations epic, by the user's standing
decision for these plans. The leak check (`pkg/journal/journaltest/prof`, `internal/prof` once
#4000 lands) and the KV fault wrapper (`pkg/metadata/kv/kvtest`) exist. The in-memory directory and
domain controller land in the epics that build their real counterparts, each held by its own
conformance suite. The §1.5 instruction, copied verbatim, says epic issues exist before "E2's pull
request": that is the skill's red-suite epic, which this plan does not have, so the clause binds no
epic here.

**Naming.** v1 is the identity code on `feat/storage-v2` today:
- `pkg/identity` and `pkg/identity/ldap`;
- `pkg/auth/sid`'s uid-to-SID mapper;
- `internal/auth/netlogon`;
- `internal/vfs/admit`'s minimal resolver.

v1's Kerberos and NTLM code is already gone from the branch; it remains on `develop`. v2 is RFC 18's
identity server. No user-visible name carries a version.

**Transition policy.** Fresh installs only (#3119, route B). Nothing migrates, so RFC 18 §11's
slices are superseded (A1). What v2 keeps of v1 is moved with `git mv` where it is still on the
branch, or lifted from `develop`'s history where it is not, and rewritten against RFC 18 in the epic
that needs it.

**Defaults used from the skill's inputs:**
- output path: `.planning/rfc-18-identity-plan.md`;
- dashboards: none.

**RFC amendments in this pull request.** The user agreed to each:
- **A1. RFC 18 §11 is superseded by route B.** No shadow pass and no stored copy of uid-derived SIDs:
  an installation starts on v2. RFC 18 §11 gains a `decision:` note.
- **A2. RFC 13 Appendix B gains `identity.netbios_name`**, the installation's own NetBIOS name, which
  SMB's CHALLENGE advertises and NTLM's local-domain match reads (RFC 18 §3.5, §4.6). On a joined
  installation it is the computer account's name: a join writes it, and a change is refused while
  joined. The row also names where the CHALLENGE's DNS computer and domain names come from.
- **A3. The machine account** (RFC 18 §3.3, §3.5, §5.1, §9.2 and §10; RFC 13 §7 and Appendix B's
  `identity.directory`; RFC 16's `SEC‖id‖version` row; RFC 25 §3.9):
  - on a joined installation, the service names the computer account holds are keyed from the
    machine password, tagged with the account's key version number; every other name a node
    answers on keeps an imported keytab, and an imported key for a name the account holds is
    refused;
  - the machine password rotates in RFC 13 §7's order, sealed first and then set at the domain
    controller, resumably; a keytab's and a machine password's previous version is kept for
    RFC 18 §3.3's retention, a restart included, as RFC 13 §7 and RFC 16's row now say, and the
    management API's signing key's until the last access token it signed has expired (RFC 13 §7,
    RFC 16's `Secret.Version`, for RFC 23 §5.3);
  - an online join seals the password before it creates the account, and refuses an existing
    account unless the request takes it over;
  - an offline join takes a computer account an administrator created, with its password, refuses
    one that does not advertise AES, and reports which service names it holds; the handed-over
    password derives no Kerberos key, so no ticket under a key its creator knows verifies; the
    join's remaining ceilings, the network path and the owner's delegation right, are RFC 18
    §3.4's decision;
  - the directory record may name a domain controller address and a DNS server, used instead of
    the domain's DNS service records;
  - the join's state, the secure channel's health and the last rotation are reported, with a
    `machine_account_unhealthy` condition whose two causes clear apart, registered in RFC 25 §3.9;
  - RFC 18 §10 gains the rows "AES only", "derived keytab", "online join", "offline join",
    "machine account health" and "NetBIOS name while joined".
- **A4. Kerberos is AES only** (RFC 18 §3.3): the keytab holds AES keys, an online join sets
  `msDS-SupportedEncryptionTypes` to `0x18`, an offline join refuses an account without both AES
  bits, and DES and RC4 tickets are refused.
- **A5. A user holds two secret references, one per wrapping key** (RFC 16 §2.3's `User`):
  `Password`, sealed under the `storage` key, and `NTHash`, sealed under the `protocol` key and zero
  while NTLM is off, as RFC 13 §7 seals each.

- **A6. Review fixes to RFC 18's Kerberos and PAC rules**: the PAC's server checksum is computed
  over the PAC's bytes as received, and only the first buffer of a type is used (§3.4); §10 gains
  the rows "clock skew" and "service name" for §3.3's two MUSTs that had none; NTLM routes a UPN
  sign-in and the directory's realm to pass-through, and counts an unknown domain apart (§3.5,
  §9.2).
- **A7. Second review's fixes** (RFC 18 §2.6, §3.4, §3.5, §4.6, §5.1 and §10; RFC 13 Appendix B;
  RFC 16 §2.3 and `SEC‖id‖version`; RFC 23 §3.3):
  - pass-through keys the MIC and the key exchange with the reply's `UserSessionKey`, refuses a
    missing or zero one, and checks the reply's `LogonDomainID`;
  - a join records one domain controller and resumes on it; the resume probe has three answers;
    the secure channel falls back to the previous password on any controller until the retention
    passes; the online join's administrator credential is never stored or logged;
  - identity's `State` carries the machine password's versions, with an `Apply` row;
  - a local user or group name never holds `@` or `\`; domain routing folds as §4.6 does, and an
    alternate UPN suffix is `unknown_domain` by a `decision:` note;
  - one resolution's directory queries stop at 20 seconds, below the request deadline;
  - `identity.netbios_name` is written upper-cased by a join and may not equal the directory's
    NetBIOS domain;
  - `Secret.Kind` gains a machine-password kind, and `Secret.Version`'s comment and RFC 23 §3.3's
    rotation bullet name the retention RFC 13 §7 keeps.
- **A8. Third review's fixes** (RFC 18 §2.6, §3.3, §3.4, §3.5, §4.4, §5.1 and §10; RFC 13
  Appendix B's `identity.directory`; RFC 16 §2.3's `Secret`; RFC 23 §3.3):
  - `Secret` gains `KeyVersion` and `HandedOver`; a version marked `HandedOver` derives no key, on
    any node and after a restart, and `State.Machine` holds the versions with both;
  - the offline join's closing rotation (two since A16) is the join's own last steps, so the join is
    done only once the rotation is confirmed; pass-through is refused until then, the previous-version fallback
    never uses the handed-over version, and §3.4's decision names the join's ceiling: the account's
    creator off the network path while the join runs;
  - a join, or a rotation's set or confirm, whose pinned domain controller goes unanswered for an
    hour fails, naming it; a join resumed without the administrator credential continues only if
    the account already accepts the sealed password;
  - the directory's domain SID is its domain object's `objectSid`, read by each new client;
  - the MIC is keyed by the exported session key, and the local session base key is
    `HMAC_MD5(NTOWFv2, NTProofStr)`; NTLM domains fold ASCII letters only;
  - `identity.netbios_name` and the directory record's NetBIOS domain are refused equal from either
    side, with a §10 row "NetBIOS name and domain";
  - a password set whose conditional write is refused deletes the NT hash it sealed (withdrawn by
    A15: the hash is put inside that write);
  - RFC 23 §3.3's rotation bullet no longer says the old version is deleted before its retention.
- **A9. NTLM turned back on is refused while the NT-hash deletion runs** (RFC 18 §3.5 and §10's "NTLM
  off" row; superseded by A16, and the rule's owner is RFC 23 §4.1, A17, A18): the administrator retries
  once it has finished, so no hash the deletion has not reached becomes valid again. This is the
  user's decision.
- **A10. Fourth review's fixes** (RFC 18 §2.6, §3.1, §3.3, §3.4, §3.5, §4.6, §5.1, §7.3 and §10;
  RFC 13 Appendix B's `identity.netbios_name`; RFC 16 §2.3's `Secret`):
  - a key version number is written with its version and never changed: an unconfirmed one is
    reported, and the fallback to each held derived key verifies its tickets; `HandedOver` is bound
    into the sealed value's additional data;
  - "the previous version" is the newest confirmed one, and a rotation after a failed one sets the
    failed one's sealed version, so at most one unconfirmed version is in force;
  - a failed join leaves the installation not joined, `identity.netbios_name` written only at a
    join's last step and restricted to 15 bytes of `[A-Z0-9-]`;
  - the throttle keys on the name folded and qualified by its route (superseded by A12, which keys
    it on the user part); realms, NetBIOS names and
    service names compare with ASCII letters folded everywhere;
  - identity refuses a 24-byte `NtChallengeResponse`; the replay cache keeps an entry until its
    authenticator's time plus the skew;
  - the key version number is kept at 32 bits, and the account's service names are read again at
    each join and rotation (§3.3);
  - §10 gains "ticket addresses", for §3.3's client-address MUST, and "rogue domain controller",
    for the secure channel's server-credential check, and clauses in "logon throttle", "replay",
    "pass-through" and "machine account health";
  - `State` holds both secrets' versions in one shape, #4059's `secrets.Version`.
- **A11. One sign-in mints in one batch** (RFC 18 §2.6 and §4.1's mint, §10's new "mint burst" row;
  RFC 16 §3's `Minter`, whose `CreateUser` and `CreateGroup` become one batched `Create`): every
  principal a sign-in, lookup or resolution needs is minted in one transaction with one principals-
  generation raise, and `ErrExist` refuses the whole batch. This is the user's decision.
- **A12. Fifth review's fixes** (RFC 18 §2.6, §3.1, §3.3, §3.4, §3.5, §4.1, §5.1, §7.2, §7.3, §8.1,
  §9.2 and §10; RFC 13 Appendix B's `identity.netbios_name` and `identity.directory`; RFC 17 §4.3;
  RFC 23 §2.1's sketch; RFC 18's two figures):
  - identity's `Deps` takes the one `*kvstore.Store`, as `vfs.Deps.Meta` does, through the `Store`
    interface identity declares (A19); §8.1 gives `PasswordHashes` and `NTLMSetting` their shapes;
    RFC 17 §4.3 lists `ErrLogonFailure` and `ErrUnknownPrincipal`; `Keys.Session`'s chain is stated
    on `Keys` (§3.1);
  - the throttle keys on the user part without its domain or realm, so every spelling of one user
    shares a count, and §7.3's row and §10's are mended;
  - a mint's re-runs continue while each binds a principal the one before did not, and a name
    another principal holds is minted without a name rather than failing (§4.1, §10's "name held at
    mint");
  - a call whose resolution went stale resolves once more and is served that second caller, so
    steady raises never starve it (§7.2, §10's "steady raises");
  - one sign-in's identity work, a pass-through's wait and call included, shares §5.1's 20 seconds;
  - the directory record names its schema, and a join is refused against an `rfc2307` directory;
  - pass-through refuses a guest logon; the PAC's server signature type is pinned to the service
    key's; another forest domain's PAC SIDs are dropped, never fatal;
  - the computer account's names include, on each host name its `servicePrincipalName` holds a
    `host/` name for, every service `sPNMappings` maps to `host`;
  - the API stores the offline join's password marked `HandedOver`, and the join refuses a version
    without the mark; an online join takes `ou` and `dns_host_name`; the join reports the object's
    owner and delegation attribute, and §3.4's decision names the owner's delegation ceiling;
  - turning NTLM back on is refused as the setting's own rule (A13 moves the refusal to the API's
    route);
  - §10 says where the in-memory directory and domain controller stand in,
    what each suite holds to real AD, and that the NETLOGON wire rows run only in
    `integration/ad-dc`;
  - RFC 13's `identity.netbios_name` and `identity.directory` rows compare with ASCII letters
    folded, and the second names the schema;
  - RFC 13's `identity.directory` row makes the whole record written by `admin` only, as
    `identity.oidc` is, in the same words as #4059's A1 (the user's answer to #4059's O9).
- **A13. Sixth review's fixes** (RFC 18 §2.7, §3.5 and §10):
  - turning NTLM back on while the NT-hash deletion runs is refused by the API's settings route,
    since a section's validator reads no operation; A12's "at validation" is withdrawn (superseded
    by A16, and the rule's owner is RFC 23 §4.1, A17, A18);
  - the online join's administrator credential is held under the operation's ID before the write
    that creates the operation, so the join's first step never runs ahead of it;
  - "rogue domain controller" alters a real controller's server credential through a fault wrapper,
    since a second domain's controller refuses the client first, and §10 gains "NETLOGON wire" for
    the retry only before the request was sent, the AES-only negotiation and the sealed channel;
  - "PAC" gains a clause for another forest domain's SID: dropped and counted, the sign-in kept;
  - §2.7 places `ErrLogonFailure` and `ErrUnknownPrincipal` in `vfserr`, as RFC 17 §4.3 does.
- **A14. Seventh review's fixes** (RFC 18 §3.5, §4.1, §4.5, §5.1 and §10; RFC 13 Appendix B's
  `identity.directory`):
  - a principal minted without a name has no name spelling: `qualified` and `lsarpc` answer its
    SID as unmapped, and its NFSv4 owner string is its decimal uid or gid on any proof;
  - the join's default `Computers` container is the domain's, not checked against the record's base;
  - a directory record naming no schema is `ad`, in RFC 13's row as in #4059's.
- **A15. Eighth review's fixes** (RFC 18 §3.3, §3.5):
  - a password set wraps both hashes before its `Write` and puts them inside it, so a refused
    write stores no NT hash; A8's deletion of the sealed NT hash is withdrawn;
  - the online join's LDAP connection is verified as §5.1's is, dropping v1's `InsecureSkipVerify`;
  - the secure channel's server-credential check is a MUST in §3.5's text;
  - a resumed seal step takes the unconfirmed version it already tagged rather than sealing another;
  - a rotation is complete at its confirm, where an offline join becomes joined (at the second
    rotation's confirm since A16, and only at the number A17 requires), writes
    `identity.netbios_name` and clears the alert's rotation cause; the prune changes none of them;
  - §3.3 says which host names a node answers on.
- **A16. Ninth review's fixes** (RFC 18 §2.6, §3.3, §3.4, §3.5, §4.1, §4.2, §4.6, §5.1, §5.2,
  §5.3, §9.2 and §10; RFC 16 §2.3's `Installation` and §3's `Minter`):
  - in the realm of an `ad` directory a ticket without a PAC is refused, and §4.2's step 2 is
    skipped there, so a local user is reached only through a `krb` row;
  - a directory record whose entry gives up a name gives it up at once, and a rename asks the
    directory about a directory principal holding the new name, so a swap resolves;
    `identity_renames_unnamed_total` counts it;
  - a rotation probes before every set and completes at a confirm whose number differs from the
    tag, reporting it;
  - a failed join keeps the one version it sent to a controller, as a failed rotation does, and
    prunes the rest (superseded by A17: each version it sent, at most two);
  - turning NTLM on is refused until a deletion has completed since the last turn-off, and setting
    it off again starts a new one;
  - an offline join rotates twice, so the handed-over password is not the controller's previous one;
  - the join's state and last rotation are the installation's status (stored on
    `Installation.Join` since A17), the channel's health a node condition;
  - the directory record's realm is upper case, compared exactly in a Kerberos name;
  - while `directory_unreachable` is raised, in-grace entries are served without a query, with one
    probe in 10 seconds; the cache key folds names;
  - `identity_pac_sids_dropped_total` gains a `reason` label;
  - RFC 16's `Installation` gains `MachinePassword`, `MintBatch` an `Unnamed` flag, and `Rename`
    gives a name up with `""`;
  - §2.6's `Deps` gains the tracer, and its fields arrive with their readers; `FindOpts.Mint` is
    the filesystem's to set.
- **A17. Tenth review's fixes** (RFC 18 §2.4, §3.4, §3.5, §4.2, §5.1, §5.3, §9.2 and §10; RFC 13
  Appendix B's `identity.directory`; RFC 16 §2.3's `User` and `Installation`, §4.2's `PX` row; RFC 25
  §3.3 and §3.9):
  - a `krb` row is linked for a SID, a machine's mint storing its PAC's user SID and an operator's
    link in the directory's realm the SID the directory holds for the name, and a PAC binds to it
    for a record the row selected, so the operator's link is reachable in the realm where a PAC is
    required and follows the account, not its name;
  - a PAC is required, and §4.2's step 2 skipped, in the directory's realm whatever its schema,
    unless the record's `require_pac` is false; a refusal counts as outcome `no_pac`; only an `ad`
    record's realm must hold no lower-case ASCII letter;
  - the offline join records the key version number it verified the handed-over password at, and
    its second rotation's confirm requires that number plus two at a controller accepting the
    version, so a creator's set between the rotations fails the join; an ordinary confirm fails
    when the controller does not accept the sealed version, and counts a mismatch; "accepts" is a
    verified server credential;
  - a failed join keeps each version it sent, at most two, pruned by the next join to complete;
  - the join's state and last rotation are stored on `Installation.Join`; the rotation cause is the
    installation condition `machine_password_rotation_failed`, the channel's the node condition
    `machine_account_unhealthy`;
  - `directory_unreachable` is node-scoped, and a miss while it is raised fails at once; the
    recovery's refresh burst is a ponytail;
  - a rename takes a held name only on a definite answer about its holder, and one answer's renames
    raise the principals generation once;
  - RFC 18 §3.5 cites RFC 23 §4.6 as the one owner of the refusal of NTLM turned back on and its
    stored state (§4.1 since A18);
  - the plan: the Samba fixture's parts each counted once (E5's Kerberos part, E6's TLS part, E7's
    join part), and the keytab's and machine password's revocation report made with their prunes.
- **A18. Eleventh review's fixes** (RFC 18 §3.5, §4.2 and §10):
  - RFC 18 §3.5, epic 2 and O5 cite RFC 23 §4.1, where #4050 defines `Installation.NTLMOff` and the
    refusal of NTLM turned back on; its §4.6 only refers back;
  - the offline join's "plus two" is read on the pinned controller, and the guarantee is that
    controller's: another one still accepts the handed-over password until the sets replicate;
  - an operator's `krb` link takes the directory's SID from a fresh answer only, as a rename does;
  - O3 records the tree kept across a guest or anonymous re-authentication, RFC 22's to close; O5
    closes what #4050 now names; O9 records which `identity.directory` row is kept.
- **A19. Leftovers from the epic breakdowns' reviews** (RFC 18 §2.6, §3.1, §3.5, §3.7, §4.1, §6.1,
  §8.1, §10 and §11; RFC 16 §2.3 and §3; RFC 7 §7.4):
  - a principal marked deleted signs in as an unknown name does, logon outcome `logon_failure`, and
    only a `Disabled` one gets `disabled`: RFC 16 §3's `DeleteUser` deletes the name indexes in the
    mark's transaction (RFC 23 epic 2's R39, R40), so sign-in finds it by no name (epic 4's R14);
  - `ReadOnlyCause`'s values are `ReadOnlyNotNarrowed`, `ReadOnlyGrant`, `ReadOnlyShare` and
    `ReadOnlyClient`, the prefixed names epic 1 declares;
  - `Deps.Store` is a `Store` interface identity declares with two methods, `Principals()
    kvstore.Principals` and `ControlPlane() kvstore.ControlPlane`, the second for
    `ControlPlane.Write`. Each later epic adds a method only when its first reader lands, so the
    `Minter` view, `Minter() kvstore.Minter` (RFC 16 §3), arrives with E2, which builds it on
    `*kvstore.Store`. It has no `Close`, so the server cannot close what it was handed, which the
    type holds rather than a test; a node passes its `*kvstore.Store` unchanged, which implements
    every view. It is not narrowed further to a read interface: `ErrUnavailable`'s tests run over
    a real kvstore on `kvtest.FaultKV`, which a narrower interface would not make easier;
  - §2.6 no longer calls the `Minter`'s writes identity's only ones: identity also writes the
    installation's join and rotation records (epic 7's D5) and the scheduled rotation's operation
    with its audit record (epic 7's D11), all through `ControlPlane.Write`; §4.1's one-path rule now
    names the principal records it mints;
  - RFC 16 §3's `Principals.SharePolicy` is dropped: resolution builds `SharePolicy` from one
    `ShareIndex.Share` read, whose share carries `GrantVersion` (RFC 23's plan's epic 2, D20), and
    RFC 16 §2.3's `Share` gains that field. `ManageGIDs` leaves `SharePolicy`, and `ExportPolicy`
    marks it deferred with `AUTH_SYS` to RFC 21's plan, as the built `ExportPolicy` has none
    (this plan's deferral ledger); RFC 18 §6.1's `Resolver` and §11's slice 2 cite the read;
  - §8.1's `NTLMSetting` names its field `Generation`, as the built setting record does
    (`entity.Setting.Generation`), so RFC 23's tracked read compares one field;
  - §3.1's `NTLMAuthenticate` drops `MIC` and `AVFlags`, which nothing authenticates: identity
    reads the flags from `NTResponse`, which the proof authenticates, and the MIC from `Raw`, and
    §3.5's MIC rule and §10's "NTLM MIC" row name those two sources;
  - §6.1's `Caller` gains `Group`, the credential's primary group a create stamps, as admission's
    `entity.Identity.Group` carries it today: an unsquashed claimed caller's gid, zero otherwise.
    Without it, a file an `AUTH_SYS` caller creates gets its stored primary group, not its gid,
    and the caller loses the access it had through that gid. `Resolve` takes the narrowing cause,
    a `ReadOnlyCause`, in place of `readOnly bool`, and `ReadOnlyShare` splits into
    `ReadOnlyShare` (the policy's `ReadOnly` flag) and `ReadOnlyClient` (a client rule), so the
    cause admission knows reaches `Caller` and maps one to one onto RFC 7's `NarrowedByShare` and
    `NarrowedByClient`. The change that routes admission's resolution through `Deps.Identity`
    lands after this one. Epic 1's T1.3 signature and epic 3's T3.6 follow it.
- **A20. `EvidenceDigest`** (RFC 18 §3.1): `Evidence`'s `digest` is typed `EvidenceDigest`, a
  named `[32]byte` declared beside it, so epic 1's no-key check exempts that type alone and still
  rejects any other byte array in a type that must hold no key.
- **A21. Epic 3's breakdown folded into RFC 18** (RFC 18 §2.6, §3.1, §3.8, §6.1, §6.3, §7.1, §7.2,
  §9.2 and §10; epic 3's §9 and its D1, D3, D4 and D6):
  - §6.1's `Resolver` gains `Current() uint64`, the serial of the `State` a resolution starting now
    reads, so S1's surface gains it; epic 3's T3.3 adds it on `*Server`. The serial is a field of
    `State` (§2.6), so `Resolve` stamps the serial of the `State` it loaded and `Current()` is one
    load of the current `State`. `Apply` raises the serial only when the applied `State` differs,
    under one lock across its load, compare and store, so two concurrent `Apply`s never give two
    differing `State`s one serial (§10's "one serial per `State`" row), and `Caller.Built` holds
    it, not the principals generation, so `identity.ntlm` turned off with no principal change still
    drops cached callers;
  - the caller cache is admission's, not identity's (§2.6), and holds the whole `Caller`, grants
    and flags included (§7.1), keyed also on the read-only cause admission handed `Resolve`, so it
    needs neither the netgroups' nor the share list's version;
  - a caller with a zero `Fresh`, a local principal's, is never stored (§7.1), so a disable
    reaches its next call with no `State` applied; §10's "disable takes effect" and "NTLM off"
    rows follow;
  - `Evidence` keeps no digest and A20's `EvidenceDigest` goes: `Key()` digests the whole
    `Identity` on each call (§3.1, §6.1), since an unexported field set at sign-in is lost
    crossing a node channel;
  - the groups of the evidence's verified SIDs include each mapped principal's store closure (§6.3);
  - §3.8's expiry is refused by the adapter, which alone knows which requests release state, and
    `Resolve` never checks `Expires`, so epic 5 owns only the `Expires` value and epic 8 no longer
    tests a refusal at `Resolve`;
  - §9.2 names the caller cache's metrics, `vfs_caller_cache_lookups_total{result}` and
    `vfs_caller_cache_evictions_total`.

## 1. Introduction

### 1.1 What we are building

RFC 18's "Start here" and §2.6 describe the result: one identity server on every node, which signs
in, maps spellings, resolves a caller per share, and checks an API account; `*vfs.Filesystem` and
the management API call it, and the adapters reach it only through `vfs.Service`.

What replaces what:

| v1 | v2 | Fate |
| --- | --- | --- |
| `pkg/identity` (resolver, cache, link store) and `pkg/identity/ldap` | `pkg/identity`, RFC 18 §2.7's contract; `internal/identity/directory` | deleted by RFC 23's plan's epic 1 (§6 O4); the LDAP provider is lifted from history into `internal/identity/directory` in epic 6 |
| `pkg/auth/sid/mapper.go` (RID derived from a uid) | the RID counter (RFC 18 §2.3, §4.4) | deleted by RFC 23's plan's epic 1; `sid.go` and `wellknown.go` stay |
| `internal/auth/netlogon` | `internal/identity/netlogon` | left in place by RFC 23's plan's epic 1; moved with `git mv` in epic 7 |
| `internal/vfs/admit`'s minimal resolver | `identity.Resolver` (RFC 18 §6) | moved into identity and extended in epic 3 |
| `internal/vfs/shares.go`'s `SignIn`, `Spell` and `Find` stubs (`ErrAccess`) | calls into `vfs.Deps.Auth` and `Names` | replaced in epics 3 and 4 |
| config keys `kerberos.*`, `ldap.*`, `identity.machine_sid`; `DITTOFS_KERBEROS_*`, `DITTOFS_LDAP_*` | `identity.*` settings and `Secret` records (RFC 13 Appendix B, §7) | refused by the RFC 13 plan's bootstrap loader |
| `test/integration/ad-dc`'s tests importing `pkg/identity/ldap` and `internal/auth/netlogon` | the directory's and domain controller's suites against real AD | rewritten in epics 6 and 7 |
| `dfs netlogon test` | RFC 23's `test-directory` action and the secure channel's health in node status (§6 O5) | deleted with `cmd/dfs`'s v1 bodies by RFC 23's plan's epic 1 |
| `dfsctl idmap` and `dfsctl identity-provider` | `Spell`, `Find` and grants by principal (RFC 18 §4.1); the `identity.directory` record | deleted with `cmd/dfsctl`'s v1 bodies by RFC 23's plan's epic 6 (T6.1); not rebuilt |
| `feat/storage-v2`'s local user names holding `@` or `\` (`users.go` accepts `alice@corp`) | refused `ErrInvalid` (RFC 18 §4.6), so an NTLM name with either is never local | dropped in epic 2 |
| develop's join options `ou`, `spns`, `dns_host_name` | `ou` and `dns_host_name` as the online join's parameters (RFC 18 §3.5); RFC 18 §3.3's fixed `cifs/` and `host/` names | `spns` dropped: another name keeps an imported keytab (RFC 18 §3.3) |
| develop's `kerberos.machine_account.account_name` and `dc_address` | `identity.netbios_name` (A2); the directory record's domain controller address (A3) | refused by the RFC 13 plan's bootstrap loader |
| develop's LDAP `idmap: rid` mode, a uid derived from a RID and so stable across installations | uids and gids allocated from `identity.id_range` (RFC 18 §2.3) | dropped |
| develop's LDAP `nested_groups`, `max_group_results` and `timeout` | nesting always followed (`tokenGroups`, D6), the group cap (RFC 18 §2.5), RFC 18 §5.1's query timeout and bound | dropped as settings |
| develop's `User.DisplayName` and `LastLogin` | none: RFC 16 §2.3's `User` holds neither | dropped |
| `dfsctl user create --host-uid` and `--host-gid` | `--uid` and `--gid`, the uid and gid of RFC 23 §3.5's user write | rebuilt by RFC 23's plan's epic 6 (T6.5) |
| squash modes `root_to_admin`, `all_to_admin` | `Squash` of `none`, `root` or `all` (RFC 18 §6.2), admin only from a share grant (ID6) | dropped |
| develop's `kerberos.max_clock_skew` | a fixed 5 minutes (RFC 18 §3.3) | dropped |
| develop's `kerberos.identity_mapping.default_uid`, a uid for a principal not in the static map | a refusal: a Kerberos name no step maps is refused (RFC 18 §4.2) | dropped |
| develop's `RootKeepsAdmin` bypass at the share gate (`CLAUDE.md` invariant 2) | admin only from a share grant (RFC 18 §6.5, ID6) | dropped |
| develop's SMB fallback to a guest session on a failed logon (`session_setup.go`) | `ErrLogonFailure` and no session (RFC 18 §3.6, "no map to guest") | dropped |
| develop's share `default_permission` | explicit grants, an everyone grant among them (RFC 18 §6.4) | dropped |
| develop's NTLM retry across five domain spellings | RFC 18 §3.5's domain table, one route per message | dropped |
| develop's resolver error TTL (10 s) | errors never cached (RFC 18 §5.4); O8 measures the cost | dropped |
| develop's foreign-SID→uid table (`handlers/sid_mappings.go`) | a directory SID minted as a principal (RFC 18 §4.4); another domain's SID is `ErrUnknownPrincipal` | dropped |
| develop's SID-keyed share grants with no local user (`models/sid_share_permission.go`) | a grant names a principal by ID; a directory SID resolves first through `resolve-principal` (RFC 23 §3.5) | dropped |
| develop's netgroups (`dfsctl netgroup`) | RFC 16's `Netgroup` records in a share's export policy (RFC 23 §3.2) | kept, by RFC 23's plan; NFS-side, so this plan builds nothing for them |
| `dfsctl netlogon status`, `dfsctl netlogon rotate` | the secure channel's health in node status; RFC 23's `rotate-machine-password` (§6 O5) | deleted with `cmd/dfsctl`'s v1 bodies by RFC 23's plan's epic 6 (T6.1) |
| develop's NFS RPCSEC_GSS Kerberos | RFC 18 §3.3 over RFC 21 §10 | deferred with the NFS side (§6 O2) |
| `docs/guide/identity.md` and `windows-ad-setup.md`: `msDS-SupportedEncryptionTypes` `0x1F`, an exported keytab with RC4 keys; `configuration.md`'s `kerberos.*` and `DITTOFS_KERBEROS_*`; `smb.md`'s machine account and map-to-guest; `security.md` | `0x18` and AES keys only (A4); the join and the derived keytab (A3); `identity.*` (RFC 13 Appendix B); no map to guest (RFC 18 §3.6) | rewritten in epic 7, but `configuration.md`, which #4059's epic 2 rewrites and epic 7 adds identity's section to (#4059's O8) |

**Dependency limits.** Kerberos runs on `gokrb5`, NETLOGON on `go-msrpc`, LDAP on `go-ldap`, and
argon2id on `x/crypto`, all already in `go.mod`. On `feat/storage-v2` the only importer of
`jcmturner/gokrb5/v8` is the API's identity-provider handler, which RFC 23's plan's epic 1 deletes,
so epic 5 adds it back. The SMB wire side is RFC 22's (`gss`).

### 1.2 How the plan is organised

- Epic 1 declares the surface.
- Six middle epics on three tracks:
  - Track A: resolution, then NETLOGON and the machine account;
  - Track B: local NTLMv2 sign-in, then Kerberos and the PAC;
  - Track C: principals and accounts, then the directory.
- The integration epic composes identity into the node and runs the rows that need several middle
  epics together.
- The E2E green epic waits for an SMB adapter serving through the node.

RFC 18's suites paragraph puts Tier 1 and Tier 2 in `unit`, and the directory's and domain
controller's suites also against real AD in `integration/ad-dc`; the `e2e/cross-protocol` rows it
names are RFC 17's and RFC 19's. Epic 9 runs its Tier 2 rows over SMB in `unit`, adds no test to
`e2e`, and restores the `integration/kerberos` cell to capture an MIT KDC's tickets, which the RFC
does not name (epic 9's D1 and D3, pending the user's answer). None keeps a `known.yaml`, so each
test lands green with the epic that makes it pass.

### 1.3 What epic 1 must deliver

- **The contract, `pkg/identity`** (RFC 18 §2.7):
  - the value types `pkg/vfs` holds today, moved, with `pkg/vfs` aliasing them so adapters import
    `pkg/vfs` alone;
  - `Caller` (RFC 18 §6.1), which is new: the one there now, `internal/vfs/authz.Caller`, has
    another shape, and is rebuilt on the new one in epic 3;
  - `ErrLogonFailure` and `ErrUnknownPrincipal` in `vfserr` (RFC 17 §4.3, A12);
  - the interfaces of RFC 18 §3.1, §4.1, §6.1 and §8.1, without `TokenVerifier`;
  - `NewHashes`'s signature.
- **The server, `internal/identity`:** RFC 18 §2.6's `Deps`, `New`, `Apply`, `Start`, `Stop` and
  `State`, with stub bodies behind final signatures. `HoldJoinCredential` (D8) is epic 7's, its
  first consumer, since the operation ID it is keyed on arrives with RFC 23's runner.
- **The seams it exposes:**
  - `vfs.Deps.Identity`, `Auth` and `Names`;
  - identity's `Deps` with the store, the clock, the logger and the registry. Every other field of
    `Deps` and `State` is added by the first epic that reads it (rule 12): the secret provider and
    the settings in epic 2, the logon sink and the tracer in epic 4, the keytab in epic 5, the
    machine password in epic 7.

It declares no internal interface beyond RFC 18's own. It lands after RFC 23's plan's epic 1 has
deleted v1's `pkg/identity`, whose path it reuses, and needs nothing of #4059.

### 1.4 The test catalogue and its components

There is no test-foundations epic (see the header).

**The catalogue.** RFC 18 §10's rows and invariants ID1 to ID14 (§9.1), each in exactly one epic's
**Done when:**, or split into halves each epic names ("NTLM MIC" and "NTLM domain" between epics 4
and 7, "logon throttle" between epic 4, for its local user, and epic 7, for the domain controller's
count, "NTLM off" between epics 8 and 9, "root" between epic 6 and the deferred NFS side). The
NETLOGON wire rows RFC 18 §10's "Where the in-memory ones stand in" names, "rogue domain controller", "zeroed secure channel reply" and "NETLOGON wire", run
in `integration/ad-dc` only (D11). The Tier 2 rows run through the SMB adapter, so they land in the E2E green epic; Tier
1 rows that need several middle epics land in the integration epic. Two Tier 2 rows need no adapter,
and the integration epic runs them in-process against identity: "admin needs proof" (its Kerberos
and PAC halves) and "NTLM without a domain controller"; it also runs "NTLM off"'s password-set half
in-process, ahead of epic 9. RFC 18 §3.8's expiry is the adapter's refusal, not `Resolve`'s (A21):
its §10 row, "expiry", drives it over NFS and stays deferred, and RFC 22's "§4.1 expired session"
row drives it over SMB.

Deferred with the NFS side or OpenID Connect (§6 O2): "one uid, two proofs", "client in the key",
"root" (its `AUTH_SYS` clauses; its directory clause is epic 6's), "error is not "unknown"",
"owner strings", "expiry", "`ManageGIDs`", "`AUTH_SYS` from the directory", "mint from a claim,
guarded", "lookup cap", "token checks", "key-set outage" and "unlinked subject"; the `AUTH_SYS` halves of "squash order follows the proof" and "admin needs
proof"; the NFS halves of "disable takes effect" and "no file spelling"; and `FuzzOwnerString`.
"roles grant nothing" is RFC 23 §12's row, run by RFC 23's plan.

**Scenarios from other sources:**
- a share with no grant admits no NTLM user (RFC 23 §3.2), in epic 3;
- an SMB sign-in by a user created through the API with `set-password` succeeds (#4053), in the
  integration epic;
- an AD user signs in over Kerberos and over NTLM pass-through on an installation joined offline
  and pointed at an explicit domain controller (develop's `windows-ad-setup.md`), in epic 7.

**The known-failure mechanism.** None. No suite RFC 18 names keeps a `known.yaml`.

**The test components:**
- the leak check, `pkg/journal/journaltest/prof` (`internal/prof` once #4000 lands);
- `pkg/metadata/kv/kvtest`'s fault wrapper, for the store errors §10's rows inject;
- `pkg/identity/identitytest`'s in-memory directory (epic 6) and domain controller (epic 7), each
  standing in where D11 says. Each lands with its real counterpart, held by the same conformance
  suite, which also runs against real AD in `integration/ad-dc`;
- NTLM messages built from MS-NLMP §4.2.4's published vectors (epic 4), and signed test PACs built
  with the test realm's keys beside PACs captured from the Samba fixture with their keys (epic 5);
- `test/integration/ad-dc`'s Samba fixture, each part reworked by the epic whose rows first need it
  (epics 5, 6 and 7).

### 1.5 General rules for each epic

> **Instruction for whoever expands an epic into its detailed description and subtasks,
> human or AI:**
>
> - **Creating an epic from this plan: use the `epic-breakdown` skill.** Whenever the user
>   asks to create an epic from this plan, or to expand, detail or break one down, run the
>   `epic-breakdown` skill (`.claude/skills/epic-breakdown/SKILL.md`) on this plan and that
>   epic, rather than writing the epic document freehand. It extracts the RFC's MUST and
>   MUST NOT into numbered requirements, estimates each subtask in man-days and suggests
>   the pull requests. A human doing it by hand follows the same skill.
> - **Epic and subtask, nothing else.** The units of work are the epic and its subtasks,
>   with subtask ids `<e>.<n>` (`subtask 4.3`, or `T4.3` for short), assigned by the epic
>   document. No other word names
>   them: not task, ticket, story, step or phase, in headings, tables, ids or prose.
> - **The epic stands alone for what to build.** Its requirements, subtasks and decisions
>   are in the epic document itself, which never refers to this plan for them or says "see
>   the plan": the RFC sections it implements, the interfaces it builds on, the
>   subtasks, and a short legend of the names it borrows from this plan (E1, E2, S1, the
>   integration epic, …). It cites the numbered rules below, without copying them, in a
>   table of how each applies: each row names its rule by number and bold title, which
>   says what the rule requires, and the table links this §1.5 with a full link (the
>   plan's path and the section's anchor) and the `CLAUDE.md` sections that hold a rule,
>   so the epic reads alone and its reader can still open each rule's text in one click.
> - **The epic document records decisions, not progress, like this plan.** It has no
>   status fields, no checkboxes to tick and no sections to keep up to date as the work
>   goes on. It is revised through a pull request only when a decision changes.
> - **Subtasks are not pull requests.** A subtask is ideally up to 5 man-days. The owner
>   ships subtasks as they see fit, one pull request each or several together; the epic
>   document only suggests a grouping, each suggested pull request ideally up to 15
>   man-days. Cut and group by logic, readability, dependencies and a deliverable that can
>   be named, not to hit a number.
> - **Every subtask states how it meets each rule that applies to it.** A rule that does
>   not apply is named, with the reason.
> - **In the issue tracker, once each document merges,** following `epic-breakdown`
>   Step 6, their one description. Issues point at the documents and copy nothing; once
>   created, their `Estimate` and blocked-by links are the current estimate and
>   dependencies, and the documents are not revised to follow them. The
>   epic issues exist before E2's pull request lands, because each red test's
>   `known.yaml` entry names one; subtask issues come once their epic document has
>   merged. The release an epic ships in is set by the RFC's roadmap epic that its epic
>   issue sits under, never in a document and never on the epic issue on its own: the epic
>   issue and its subtask issues copy that roadmap epic's milestone, and an epic changes
>   release only by moving under the roadmap epic of the other release.

1. **Independent unit tests.** Each epic carries its own unit tests. They build on the test
   components (the leak check, `pkg/metadata/kv/kvtest`'s fault wrapper,
   `pkg/identity/identitytest`'s in-memory directory and domain controller once they land), on the
   implementation of an epic they depend on once it has landed, and only on the test doubles
   `CLAUDE.md`'s "Writing tests" allows: the in-memory KV that RFC 16's KV suite holds, the in-memory
   directory and domain controller held to their suites, and an injected clock. Tickets and PACs are
   made with the test realm's keys, as a KDC makes them, and NTLM messages from MS-NLMP's published
   vectors, never stubbed. Epic 1 declares no internal interface for a test to stand in for
   (rule 12).
2. **Fuzz every decoder of untrusted bytes** (`CLAUDE.md`, "Writing tests", the Fuzz paragraph,
   which states the property). For this RFC: `FuzzPAC`, `FuzzAPReq` and `FuzzSID`, as RFC 18 §10
   names them, and the NETLOGON reply decoder. The NTLM message decoder is RFC 20's and RFC 22's.
3. **Observability follows RFC 25.** Each epic owns the series of RFC 18 §9.2 for what it builds:
   - sign-in: `identity_authentications_total`, `identity_authentication_seconds`;
   - principals: `identity_mints_total`, `identity_unmapped_total`;
   - the PAC: `identity_pac_sids_dropped_total`;
   - resolution: `identity_resolution_refusals_total`;
   - the directory: `identity_directory_lookups_total`, `identity_directory_seconds` and the
     `directory_unreachable` condition;
   - the machine account: `identity_machine_key_version_mismatches_total`, the node condition
     `machine_account_unhealthy` and the installation condition `machine_password_rotation_failed`.

   `config_generation_lag_seconds{kind="principals"}` is RFC 13's gauge, set by RFC 23's plan's
   epic 3, not here.

   Spans follow RFC 18 §9.2's "Spans". No label or attribute carries a name, a SID, an address or a
   credential (RFC 25 §5.4). No exception applies.
4. **Profiling.** Every test runs under the leak check, and fails on a goroutine, descriptor or heap
   growth left behind. RFC 18 names no allocation budget, so there is no allocations-per-operation
   assertion.
5. **Public interface and internals** (`CLAUDE.md`, "Verifying a change"). Tests cover the internal
   API and the behaviour it enables, under `-race`, at the layer that consumes a value. For example,
   a deny-only SID is proven by a refused file decision, not by `Caller.DenyOnly` being set; a
   disable is proven by the next call refused, not by the generation raised.
6. **Known failures shrink** (`CLAUDE.md`, "Writing tests", "By kind"). No suite RFC 18 names keeps
   a `known.yaml`, so no test lands red. Should a later epic register a cell with one, a red test
   that turns green leaves its suite's `known.yaml` in the same change, since RFC 29 §4.7 fails a run
   whose known failure passes.
7. **v2 ignores v1.** Nothing imports v1's identity code once RFC 23's control-plane epic 1 has deleted its
   importers. What v2 keeps is moved with `git mv` where it is still on the branch
   (`internal/auth/netlogon`, `internal/vfs/admit`'s resolver) or lifted from `develop`'s history
   (the NTLMv2 cryptography, the replay cache and AP-REQ handling, the LDAP provider), and rewritten
   against RFC 18 in the epic that needs it. Each fixes the fail-open paths RFC 18 Appendix B
   names. `pkg/auth/sid`'s codec and well-known SIDs stay where they are.
8. **Real dependencies for properties of those dependencies**, as `CLAUDE.md`'s "Writing tests"
   says. For this RFC:
   - what the directory's and the domain controller's suites hold to real AD, as RFC 18 §10's
     "Where the in-memory ones stand in" lists it, runs in `integration/ad-dc`, with verified TLS and referrals;
   - the NETLOGON wire rows run only there, against a real domain controller (D11);
   - Kerberos uses real tickets from the test realm's keys, and in `integration/ad-dc` a ticket the
     Samba domain controller issued (epic 5).
9. **Code comment conventions** (`CLAUDE.md`, "Code comments"). RFC 18's notes go at the code site
   that implements them:
   - the `decision:` notes of §2.1, §2.3, §2.4, §2.5, §2.6, §3.3, §3.4, §3.5, §3.6, §4.4, §5.3, §6.2,
     §6.4 and §8;
   - the `ponytail:` notes of §2.2, §2.5, §3.1, §3.3, §3.5, §5.1, §5.2, §5.5, §6.4, §7.2 and §7.3.
10. **A test must be able to fail** (`CLAUDE.md`, "Writing tests"), and nothing else would catch the
    change it guards: not the compiler, not the diff, not a later epic's tests. "An adapter never
    imports identity" stays RFC 20's import test.
11. **A symbol is exported only if RFC 18's interfaces use it.** `pkg/identity` holds the contract;
    `internal/identity` exports only what `internal/node` and the management API call. All of it is
    frozen at S1, but for `Deps` and `State`, which gain each field with the first epic that reads it
    (§1.3).
12. **Each subtask creates only what it declares.** No empty package and no stub without a caller.
    A package, an option or a test helper lands with its first consumer.

## 2. Epics at a glance

| # | Epic | Content | Subtasks | Man-days | Track | Blocks |
| --- | --- | --- | --- | --- | --- | --- |
| E1 ⛔ | The contract and the server's surface | `pkg/identity` with the value types moved from `pkg/vfs`, the errors, the interfaces; `internal/identity`'s surface; `vfs.Deps`' three fields | 6 | 6 | team | every epic |
| E2 | Principals and accounts | the `Minter` on the store's ID counters, well-known principals with root's fixed ID, the `Machine` kind, the installation's domain SID, names, `Spell` and `Find`, `NewHashes` with two secrets, `APISignIn`, NT-hash deletion | 8 | 13 | C | E6; partly E3, E4, E5; RFC 23's plan's E5 |
| E3 | Resolution | `admit`'s resolver moved into identity and completed: map, squash, groups, grant, flags; the `State`; the proof key and admission's caller cache | 7 | 12.5 | A | E7, E8; partly E5, E6 |
| E4 | Local NTLMv2 sign-in | `SignIn` for NTLMv2 against a local NT hash, the MIC, key exchange, the throttle, anonymous sessions, re-authentication | 6 | 8 | B | E5; partly E7 |
| E5 | Kerberos and the PAC | imported keytab through `Apply`, AES only, AP-REQ, the replay cache, PAC verification and binding, test and captured PACs, a Samba-issued ticket, machine principals, the Samba fixture's Kerberos part | 10 | 21.5 | B | E8; partly E7 |
| E6 | The directory | the LDAP provider lifted, paging, `tokenGroups`, the directory cache with stale grace, directory mints, the directory's domain SID, the `identity.directory` section, the in-memory directory and its suite | 8 | 22 | C | E8; partly E7 |
| E7 | NETLOGON and the machine account | the secure channel moved and hardened, pass-through, online and offline join, the derived keytab, rotation, identity's runner kinds, status, the in-memory domain controller | 13 | 32 | A | E8 |
| E8 | Integration | identity composed into the node, its `State` from reconcile, `identity.*` validators, the rows several epics meet in | 5 | 10.5 | team | E9 |
| E9 🔀 | E2E green | Tier 2 rows through SMB, an MIT ticket captured in `integration/kerberos` | 10 | 12.25 | team | — |
| | **Total** | | **63** | **125.5** | | |

**Plan estimate: 63 subtasks, 125.5 man-days, not counting epic 9.**

The skill's estimate for RFC 18's 2,516 lines, with A1 to A18, is 6 middle epics (`round(2516 / 400)`),
as this plan has. Active Directory's two halves, the directory and NETLOGON, share no state: NETLOGON
calls the directory's `Find`, its test call and its domain SID, and splitting them keeps Track A busy
after resolution.

**Legend.** ⛔ is a blocker; 🔀 waits on a synchronisation point. "team" is an epic that belongs to
no track. "Partly" means the dependent epic starts before the blocker lands (§3.3).

## 3. Synchronisation points, blockers and the split

### 3.1 Dependency graph

```mermaid
flowchart TD
  X0(["S0 RFC 23 epic 1 deleted v1 identity"]):::sync --> E1["E1 Contract and surface ⛔"]:::blocker
  X2(["#4059 S1 and S2: pkg/secrets frozen, secrets sealed"]):::sync --> E2
  X5(["#4059 epic 3: write check, tracked reads"]):::sync -. "NetBIOS cross-check, write role" .-> E6
  X5 -. "id_range CheckTx" .-> E2
  E1 --> S1(["S1 identity surface frozen"]):::sync
  X1(["RFC 23 epic 2: principals generation, positions"]):::sync -. "PGEN" .-> E3
  X1 -. "PGEN raised by mints" .-> E2
  X4(["RFC 23 epic 3: operation runner"]):::sync --> E7
  X4 -. "NT-hash deletion" .-> E2
  subgraph A["Track A"]
    E3["E3 Resolution"] --> E7["E7 NETLOGON and machine account"]
  end
  subgraph B["Track B"]
    E4["E4 Local NTLMv2 sign-in"] --> E5["E5 Kerberos and the PAC"]
  end
  subgraph C["Track C"]
    E2["E2 Principals and accounts"] --> E6["E6 The directory"]
  end
  S1 --> E2 & E3 & E4
  E2 --> X3(["RFC 23 plan E5: accounts on APISignIn, NewHashes"]):::sync
  E2 -. "Minter, NT hashes" .-> E4
  E2 -. "well-known principals" .-> E3
  E2 -. "Minter, Machine kind" .-> E5
  E3 -. "Resolver, State" .-> E5
  E3 -. "Resolver, for mint burst" .-> E6
  E4 -. "NTLM routing" .-> E7
  E5 -. "keytab handling" .-> E7
  E6 -. "Find, test call, domain SID" .-> E7
  E3 & E4 --> S2(["S2 NTLM sign-in and resolution in vfs"]):::sync
  E3 & E5 & E6 & E7 --> E8["E8 Integration"]
  X3 -. "account routes" .-> E8
  X6(["RFC 23 plan E4, E7: settings route, its test"]):::sync -. "NTLM turn-back-on refusal" .-> E8
  S3(["S3 SMB adapter serves through the node, outside this plan"]):::sync --> E9["E9 E2E green 🔀"]:::sync
  E8 --> E9
  classDef blocker stroke:#c0392b,stroke-width:3px
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

### 3.2 Synchronisation points

- **S0, before this plan.** RFC 23's plan's epic 1 has deleted v1's `pkg/identity` and
  `pkg/auth/sid/mapper.go` with their importers, and left `internal/auth/netlogon` in place (§6 O4).

  Unblocks epic 1, which needs nothing else (§1.3). Separately:
  - #4059's S1 and S2, its `pkg/secrets` surface frozen and secrets sealed and versioned, unblock
    epic 2, which adds `Deps.Secrets` and is the first epic that seals;
  - #4059's epic 3, its write check with tracked reads, carries epic 6's NetBIOS cross-check and
    its write-role test on `identity.directory`, and epic 2's `identity.id_range` check, which
    reads the ID counters;
  - RFC 23's plan's epic 2 lands the principals generation and positions, which epic 2's `Minter`
    raises and epic 3's `State` reads;
  - RFC 23's plan's epic 3 lands the operation runner (RFC 23 §4.6), which epic 7's kinds and
    epic 2's NT-hash deletion run on.

  None of these upstream epics has an owner yet (§6 O10).
- **Merge order of the plans.** This plan merges after #4059, which provides `pkg/settings`,
  `pkg/secrets` and `Prune`, and after #4050, whose A5 adds the actions and `OpKind`s this plan's operations run as, and whose
  A7 gives RFC 18 §8.1 the `Lookup` and principal-based `VerifyPassword` the sketch and epic 2 use;
  merged first, RFC 18 would name operations RFC 23 does not have. This pull request and #4050 edit
  adjacent lines of RFC 16's `Secret`; whichever merges second joins them, and `SecretOwner`'s
  comment then names a user's owner keys, `password` and `nt_hash`, as `User`'s fields here do.
- **S1, the identity surface frozen.** `pkg/identity` holds the contract, `pkg/vfs` aliases it,
  `internal/identity` builds, and `vfs.Deps` has its three fields. Unblocks epics 2, 3 and 4.
- **S2, NTLM sign-in and resolution in `vfs`.** `*vfs.Filesystem`'s `SignIn`, `Spell` and `Find`
  call identity, and admission resolves through it. RFC 22's plan's session epic can then sign in
  for real, and the #4053 MVP's NTLM half is unblocked.
- **🔀 S3, an SMB adapter serving through the node.** This is outside this plan: RFC 20's plan's
  epic 7 and RFC 22's sessions and data path. Unblocks epic 9.

### 3.3 Blockers

| Epic | Blocks | Why |
| --- | --- | --- |
| E1 ⛔ | every epic | Every epic builds on the contract and the server's surface. |
| RFC 23's plan's epic 2 | partly E2, E3 | The `State`'s generation is the principals generation that epic writes, and E2's `Minter` raises it in each batch. E3 starts on squash, groups and grants before it lands, and E2 on everything but the `Minter`'s raise. |
| RFC 23's plan's epic 3 | E7; partly E2 | The joins and the rotation are runner kinds (D8). E2's NT-hash deletion is one too; the rest of E2 does not wait. |
| #4059's S1 and S2 | E2 | E2 adds `Deps.Secrets` and is the first epic that seals a `Secret`. |
| #4059's epic 3 | partly E2, E6 | E2's refusal of an `identity.id_range` at or below the ID counters' marks, is a `CheckTx` that write check runs. E6's NetBIOS cross-check is a tracked read through its write check, and E6's write-role test runs that check on `identity.directory`; the rest of E2 and E6 does not wait. NTLM turned back on is refused at #4050's route, not by a validator (A13). |
| E2 | E6; partly E3, E4, E5; RFC 23's plan's E5 | The directory mints through E2's `Minter`. E5 mints machine principals through E2's `Minter` and `Machine` kind, and starts on the keytab and AP-REQ before they land. E4 verifies against E2's NT hashes, and starts on its throttle and MIC before they land. E3 starts on squash, groups and grants before the well-known principals land; its `ntlm_off` refusal, and E4's routing, read the `identity.ntlm` and `identity.netbios_name` settings E2 declares. RFC 23's plan's epic 5 builds its accounts directly on `APISignIn` and `NewHashes`, after this external synchronisation point. |
| E3 | E7, E8; partly E5, E6 | Pass-through maps by its verified user SID into a resolved caller. E5 binds a PAC to a record, and its deny-only SIDs reach E3's groups. E6's "mint burst" row resolves through E3's `Resolver`; the rest of E6 does not wait. |
| E4 | E5; partly E7 | Kerberos joins the `SignIn` E4 builds. Pass-through is a route of E4's NTLM domain table. |
| E5 | E8; partly E7 | The derived keytab is loaded through E5's keytab handling. |
| E6 | E8; partly E7 | E7's `resolve-principal` and `test-directory` kinds wrap E6's `Find` and test call, and pass-through checks the directory's domain SID E6 reads. |
| E7 | E8 | Integration's cross-epic rows sign in through pass-through. |
| RFC 23's plan's E4, E5 and E7 | partly E8 | E8's scenario signs in a user created through RFC 23's account routes, and "NTLM off"'s turn-back-on refusal is its settings route, built in its epic 4 and tested in its epic 7 (A13); E8's other rows do not wait. |
| E8 | E9 | E2E green runs the composed server. |

### 3.4 Splitting the work

- **Track A** takes epic 3 at S1, and is the plan's long pole: 44.5 man-days across epics 3 and 7,
  and epic 7 waits on RFC 23's runner, an upstream epic with no owner yet (O10). Squash, groups, grants and flags need only E1's types and the
  resolver it moves; the map step joins once epic 2's well-known principals land, and the `State`
  once RFC 23's plan's epic 2 lands the principals generation. Then it takes epic 7, which needs
  real AD in `integration/ad-dc` and the in-memory domain controller.
- **Track B** takes epic 4 at S1: the throttle, the MIC and key exchange first, and the NT-hash check
  once epic 2's hashes land. Then epic 5.
- **Track C** takes epic 2 at S1, then epic 6.
- **The team converges** at epic 1 and at epic 8. S2 is the point where RFC 22's plan and the #4053
  MVP pick up a real `SignIn`.

## 4. Implementation decisions

### 4.1 Directory layout

```text
pkg/identity/                   contract: value types, errors, interfaces, NewHashes (RFC 18 §2.7)    E1, E2
pkg/identity/identitytest/      in-memory directory and domain controller, with their suites (D11)    E6, E7
pkg/vfs/                        aliases pkg/identity's value types                                     E1
pkg/vfs/vfserr/                 + ErrLogonFailure, ErrUnknownPrincipal                                 E1
pkg/auth/sid/                   SID codec and well-known SIDs                                          —
internal/identity/              Server: SignIn, Spell, Find, Resolve, Lookup, VerifyPassword, Account, E1, E2–E5
                                Apply; ntlm, kerberos, pac, replay, throttle
internal/identity/directory/    the LDAP provider (only it imports go-ldap)                            E6
internal/identity/netlogon/     secure channel, pass-through, join, rotation (git mv)                  E7
internal/identity/testdata/     PACs captured from the Samba fixture, with their keys                  E5
test/integration/ad-dc/         the Samba fixture, reworked part by part (§1.4)                        E5, E6, E7
internal/vfs/                   SignIn, Spell, Find through Deps; admission's caller cache            E3, E4
pkg/metadata/entity/            User.Secret renamed User.Password, + User.NTHash (A5), with the codec; root's 0x0D; Machine     E2
pkg/metadata/kvstore/           + Minter on the IDS‖uid, gid and RID counters (RFC 16)                 E2
```

### 4.2 Decisions

**D1. The contract is `pkg/identity`, as RFC 18 §2.7 says.** This is the user's decision. The value
types move from `pkg/vfs` into it, and `pkg/vfs` aliases them, so adapters keep importing `pkg/vfs`
alone. Moving them creates no import cycle: they depend only on `entity`, `sid` and `netip`.
- **Prior art (from memory).** Samba keeps authentication in its own subsystem beside `smbd`.
- **Applied by** epic 1.

**D2. Resolution moves into identity, as RFC 18 §6.1 says.** This is the user's decision.
`internal/vfs/admit/resolve.go`, which already maps, squashes, grants and refuses a disabled
principal over the store's `Principals` view, is moved into `identity.Resolver` and completed rather
than rewritten. The caller cache is admission's (RFC 18 §7.1), keyed by `Identity.Key()`; admission
is uncached today (`internal/vfs/admission.go`'s `ponytail:`), and epic 3 builds it.
- **Prior art (from memory).** Windows builds an access token in LSA at sign-in, and the file server
  only checks it.
- **Applied by** epic 3.

**D3. A user's credentials are two sealed `Secret`s, one per wrapping key** (A5): the password's
argon2id hash under `storage`, and the NT hash under `protocol`, present only while NTLM is on. A
password set writes a new version of the password hash, and of the NT hash for a user that
holds file spellings and is not a directory principal (RFC 18 §3.5); turning NTLM off deletes every `NTHash`; deleting a user
deletes both (RFC 13 §7). This is the user's decision.
- **Prior art (from memory).** OWASP ranks argon2id first; RFC 13 §7's role split is Active
  Directory's separation of `unicodePwd` from the Kerberos keys.
- **Cost, as a `decision:` note at `NewHashes`.** The NT hash undoes argon2id for every user that
  holds one: it signs in over NTLM directly, so a copy of it with the `protocol` key, which every
  node holds, is the password. Overturned by turning NTLM off, which deletes it.
- **Applied by** epic 2.

**D4. Kerberos runs on `gokrb5`**, already a dependency: keytab parsing with several key versions,
matched by key version number, and AP-REQ decryption. Its PAC check is turned off
(`service.DecodePAC(false)`): v8.4.4's `ProcessPACInfoBuffers` always ends in a check that fails a
PAC with no logon-information buffer, which RFC 18 §3.4 accepts. So this plan decodes the PAC with
`gokrb5`'s types and verifies the server checksum itself over the raw PAC bytes with both
signature fields zeroed (MS-PAC 2.8.4), never over a re-encoding, under the key that decrypted the
ticket and of the signature type RFC 18 §3.4 pins to it, uses the first buffer of each
type and ignores later ones (MS-PAC 2.4), compares
`PAC_CLIENT_INFO` with the ticket, and builds test PACs; the ticket and full-PAC checksums need the
KDC's key and stay unchecked, as RFC 18 §3.4's decision says.
- **Prior art (from memory).** Samba and sssd run on MIT or Heimdal; `gokrb5` is the Go equivalent.
- **Applied by** epic 5.

**D5. NETLOGON runs on `go-msrpc`**, already a dependency, as v1's secure channel did; the package
moves with `git mv`. It is hardened as MS-NRPC and its 2020 and 2022 fixes require:
`NetrServerAuthenticate3` with AES and Secure RPC only (`go-msrpc`'s default capabilities include
RC4, which is refused), and `NetrLogonSamLogonEx` at validation level SamInfo4 with its extra SIDs,
over an RPC binding sealed with the Netlogon secure channel (schannel) on `ncacn_ip_tcp`, as Samba's
`winbindd` reaches NETLOGON. That transport needs no SMB session, so no Kerberos client key: the
offline join's first closing rotation sets its password over a channel the handed-over password
authenticates, and no Kerberos key is ever derived from that password (RFC 18 §3.3). v1 carried
NETLOGON on a named pipe whose SMB session signed in with `go-msrpc`'s own Kerberos stack, which
that rule would have stopped. Epic 7 opens with a one-day spike against the Samba fixture that
settles whether its domain controller answers `NetrServerAuthenticate3` and `NetrLogonSamLogonEx` on
that transport, before the epic is broken down. If it does not, NETLOGON falls back to v1's named
pipe on the controller's `IPC$`, over an SMB session signed in with NTLMv2 as the computer account,
never Kerberos: RFC 18 §3.3's rule that no Kerberos key is derived from the handed-over password
still holds, and the offline join's closing rotations run over that session. The fallback reopens
this decision's transport and the ports (445 for 135 and the RPC range, epic 7's guides). A
controller that also refuses the computer account's NTLM would leave the offline join no channel
before its rotation, which reopens RFC 18 §3.5's offline join itself (from memory, for the spike
to settle). `NetrLogonSamLogonEx` carries no Netlogon authenticator, so pass-through calls on one channel
run concurrently; only setting the channel up is serialised, where v1 held its lock across the call.
A semaphore of 10 per node bounds them: a node holds one secure channel, `MaxConcurrentApi` cannot
be read from the controller, and 10 is Windows' default for it. A call waits at most 5 s for the
semaphore, and one that cannot take it by then answers `ErrUnavailable` rather than queueing at the
controller; the NETLOGON call itself is bounded at 5 s too. Both count against the 20 seconds RFC
18 §5.1 gives one sign-in's identity work, the directory's lookups and the mints included, so a
pass-through sign-in ends inside the handshake timeout's 30 s default. Three v1 behaviours change:
- v1 re-sends a logon after a transport error mid-call (`authenticator.go`), which counts a bad
  password twice toward lockout; v2 retries only a failure from before the request was sent;
- v1 accepts a reply with no `LogonDomainID` (`securechannel.go`); v2 refuses one that is not the
  directory's domain SID (RFC 18 §3.5), and its `UserSessionKey` keys the MIC (A7), where v1 left a
  zero key;
- v1 sets `MSV1_0_ALLOW_WORKSTATION_TRUST_ACCOUNT`, as Samba's `winbindd` does; v2 drops it, so a
  computer account such as `BUILD01$` cannot sign in to files by pass-through, as RFC 18 §2.4 keeps
  a machine off files for Kerberos. The logon level `NetlogonNetworkTransitiveInformation` is
  kept.

Its secret store is replaced by `Secret` records, and its join and rotation become RFC 23
operations.
- **Prior art (from memory).** Samba's `winbindd` holds the secure channel the same way.
- **Applied by** epic 7.

**D6. LDAP is v1's provider, lifted into `internal/identity/directory`,** the only package importing
`go-ldap`. It keeps v1's filter escaping, and LDAPS and StartTLS, and
drops v1's `InsecureSkipVerify` and `AllowPlaintext`, so both are verified, the online join's LDAP
connection to its pinned controller included, where v1's join kept an opt-in `InsecureSkipVerify`
too (RFC 18 §3.5); adds RFC 2696 paging, `tokenGroups` for a user's closure (which includes the primary group
`memberOf` omits), range retrieval for large `member` values, `objectGUID` as the entry ID, a
disabled account read from `userAccountControl` or `accountExpires`, and `mail` into `User.Email`
(RFC 18 §5.1); and refuses an ambiguous answer
where v1 took the first. It drops v1's `LDAP_MATCHING_RULE_IN_CHAIN`: a closure `tokenGroups` cannot
answer is walked level by level through security groups (epic 6's D10). It keeps v1's simple bind, a distinguished name and the bind credential,
over the verified TLS; SASL is not used, since a GSSAPI bind over TLS needs a channel-binding token
`go-ldap` does not send, and a domain controller enforcing LDAP signing and channel binding still
accepts a simple bind over TLS. The cache's single flight is `x/sync/singleflight`, as v1's.
- **Prior art (from memory).** sssd's AD provider reads `tokenGroups` and pages the same way.
- **Applied by** epic 6.

**D7. The first SMB user is created through the API.** There is no offline seeding command. Tests
seed users through the store and `NewHashes`, which is the code the API calls. This is the user's
decision.
- **Prior art.** None found.
- **Applied by** epics 2 and 8.

**D8. Identity's operations run on RFC 23's runner** (RFC 23 §4.6), which RFC 23's plan's epic 3
builds (its D8): a kind is a `step.Step` and a `step.Progress` from `internal/node/step` (that
plan's epic 3, D7). The runner calls the step with the operation, its parameters and last recorded
step included, and the step answers a `step.StepResult`: the next step, whether it is done, its
result, and an `End` whose writes commit with the operation's end. The kinds are #4050's A5 names:
`resolve-principal`, a wrapper of epic 6's `Find` with `FindOpts.Mint`; `test-directory`, a
wrapper of epic 6's test call; `join-domain`, online and offline; and `rotate-machine-password`,
all in epic 7; and `identity.nt-hash-delete`, NTLM-off's deletion of every NT hash, in epic 2. Their
routes are RFC 23's. The online join's administrator credential, which RFC 18 §3.5 keeps out of the
operation's record, reaches the node's memory through `HoldJoinCredential(id, cred)`, declared in
epic 7, its first consumer, on the operation ID RFC 23's runner brings: the API's join route picks
the operation's ID and calls it before the `Write` that creates the operation, so the runner's
first step never runs ahead of the hold. The hold ends with the join, with the process, or with
the request when its `Write` is refused, so nothing tempts a caller to put the credential in
`op.Params`. The offline join's
password is sealed by the API's route with `secrets.Meta{HandedOver: true}`; the join refuses a
version without the mark (RFC 18 §3.5).
- **Prior art (from memory).** TrueNAS runs its AD join as a job.
- **Applied by** epics 2 and 7.

**D9. The store's ID counters are three `IDS‖kind` counters of their own,** uid, gid and RID, as
RFC 16's `IDS‖kind` row says: read and raised inside the `Minter` write's transaction, a uid or gid
drawn from `identity.id_range` and one a principal holds skipped. They are not `kvstore.NextID`'s,
which reserves ranges in a transaction of its own and refuses an in-transaction kind as it refuses
the shard counter. Unique protocol IDs stay `PutUser`'s existing claim and re-index; root's fixed ID
`0x0D` (RFC 16) joins `entity`'s well-known IDs, which stop at `0x0C` today; and user and group
names fold under simple Unicode case folding (RFC 18 §4.6, RFC 16's `NX‖kind‖name` row), a fold of
their own: the share-name fold, `entity.FoldUpcase`, is not Unicode case folding.
- **Prior art.** None found.
- **Applied by** epic 2.

**D10. argon2id at OWASP's parameters, with a bound on concurrent hashes.** RFC 18 §8.1 names
argon2id and states no parameters. `NewHashes` and `VerifyPassword` use m = 19 MiB, t = 2, p = 1,
stored in the hash's encoded form so a later change re-hashes at the next password set; at most
`GOMAXPROCS` hashes run at once per node, a call waiting at most 5 s and then answering
`ErrUnavailable`, so a burst of API sign-ins cannot hold the node's memory.
- **Prior art (from memory).** The OWASP Password Storage Cheat Sheet's first argon2id
  configuration; Keycloak bounds its hashing threads.
- **Applied by** epic 2.

**D11. Where the in-memory directory and domain controller stand in.** The in-memory directory
answers LDAP requests as a directory does, parsing and evaluating RFC 4515 filters, so "exact
queries" fails on a bad escape. The in-memory domain controller stands in above the NETLOGON client:
it takes the pass-through logon, the account's creation, the password set and the probe whether a
password is accepted, and answers with their results. Below it, the server-credential check, the
secure channel's challenge and credential refusals, the retry only before the request was sent,
the AES-only negotiation and the sealed channel are the client's own code, which a double there
would replace, so their rows, "rogue domain controller", "zeroed secure channel reply" and
"NETLOGON wire", run only against a real domain controller in `integration/ad-dc`, through a
fault wrapper around the client's connection to it that tears the connection or changes a reply's
bytes on cue. A second domain's controller would not do for "rogue domain controller": it refuses
the client's credential before the client checks the server's. What each suite holds to real AD is RFC 18 §10's "Where the in-memory ones stand in". A domain controller that
has not replicated a change exists only in the in-memory one, since the fixture has one controller
per domain.
- **Prior art (from memory).** v1's `fakeConn` stood in at the LDAP connection; Samba's own tests
  run `winbindd` against a real Samba domain controller.
- **Applied by** epics 6 and 7.

### 4.3 Knowingly simple implementations

Each carries a `ponytail:` marker at the code site, beside RFC 18's own:

- **A claimed identity is refused** until the NFS side lands. With no `AUTH_SYS` consumer, the
  `Resolver` answers `ErrAccess` for proof kind `Claimed`, never anonymous; a forwarded identity that
  is inconsistent with itself is still `ErrInvalid`, as RFC 18 §2.6 says.
  - *Ceiling:* NFS.
  - *Upgrade path:* RFC 18 §4.3's mapping, with the NFS side (§6 O2).
  - *Epic:* 3.
- **Logon events are log lines.** RFC 25's `logon` stream is deferred with the event streams, so
  each attempt is one structured log line carrying RFC 18 §3.1's fields, and never a credential.
  - *Ceiling:* no export to a collector.
  - *Upgrade path:* RFC 25 §4's sink, with the same fields.
  - *Epic:* 4.
- **The caches are bounded by fixed counts**, not yet by RFC 24's connection-state pool: the caller
  cache 262 144 entries (10⁴ users on 25 shares) and 2²⁴ group references across them, so a cache
  of callers each in RFC 18 §2.5's 1 024 groups stays bounded, the directory cache 65 536, the logon throttle
  65 536 pairs, and the replay cache 1 048 576, sized as at least the peak AP-REQ rate times the
  skew window (1 000 a second over 10 minutes is 600 000). Each eviction or refusal is counted per
  table, as RFC 18 §7.3 says. In-flight directory queries are capped at 64 per node, the rest
  waiting under RFC 18 §5.1's bound.
  - *Ceiling:* memory under a hostile client is bounded by the count, not the pool; a peak above
    the replay cache's sizing refuses sign-ins `ErrUnavailable`, visible in its refusal counter.
  - *Upgrade path:* charging RFC 24's pool, once its plan lands.
  - *Epics:* 3, 4, 5, 6.
- **A machine password's rotation completes on this node.** "Every node reports the previous one"
  is this node.
  - *Ceiling:* a second node.
  - *Upgrade path:* the wait on node status, with the cluster rows; RFC 18 §12 item 2 measured then.
  - *Epic:* 7.
- **Pass-through's semaphore is a constant 10 per node** (D5).
  - *Ceiling:* a domain whose controllers raise `MaxConcurrentApi` gets no more than 10 calls at once
    from a node.
  - *Upgrade path:* a setting, when a deployment shows sign-ins answered `ErrUnavailable` with the
    controller below its own limit; the 5 s waits likewise (§6.1).
  - *Epic:* 7.

### 4.4 Code sketch

The sketch is illustrative: its signatures come from the cited RFC 18 sections or from `pkg/vfs` on
`feat/storage-v2`, and the epic documents decide the final names.

**Composition.** The node builds one server and hands each consumer its interface (RFC 18 §2.6);
the adapters see none of them.

```go
// internal/node: RFC 23 §2.1 builds, §2.2 starts and stops.
ids, err := identity.New(identity.Deps{Store: st, Clock: clk, Metrics: reg, Logger: log,
	Secrets: secrets /* E2 */, Logons: logLines /* E4: §4.3's log-line sink */})
fs := vfs.New(vfs.Deps{ /* existing fields */
	Identity: ids, // Resolver, admission's step 4 (E3)
	Auth:     ids, // Authenticator behind vfs.Service.SignIn (E4, E5)
	Names:    ids, // Identities behind vfs.Service.Spell and Find (E6)
})
api := api.New(api.Deps{SignIn: ids /* APISignIn, §8.1 */})
ids.Apply(stateFromRecords(ctx, st)) // first State before Start (§2.6)
ids.Start(ctx)                       // dials no directory yet
// reconcile, once a second: ids.Apply(State{Generation: pgen, ...}) (§7.2)
// stop: fs and api first, then ids.Stop(ctx) (§2.6)
smb := smbadapter.New(fs) // reaches identity only through vfs.Service (RFC 20 §4.4)
```

**`SignIn` dispatch** (RFC 18 §3.1). The throttle runs before any credential check, and binding to a
principal before the result leaves.

```go
func (s *Server) SignIn(ctx context.Context, step SignInStep) (SignInResult, error) {
	st := s.state.Load() // one State for the whole call (§2.6)
	if s.throttle.Blocked(step.userPart(), step.Client) { // §3.1: the folded user part, before the credential (E4)
		return s.logon(step, SignInResult{}, ErrLogonFailure)
	}
	var r SignInResult
	var err error
	switch {
	case step.NTLM != nil && !st.ntlmOn():
		err = ErrLogonFailure // §3.5
	case step.NTLM != nil:
		switch st.route(step.NTLM.Domain) { // §3.5's table, against identity.netbios_name (A2)
		case local:
			r, err = s.ntlmLocal(ctx, st, step) // NT hash Secret, MIC, constant time (E4)
		case passThrough:
			r, err = s.netlogon.SamLogonEx(ctx, step) // secure channel, maps by user SID (E7)
		default:
			err = ErrLogonFailure
		}
	case step.Kerberos != nil:
		r, err = s.kerberos(ctx, st, step)
	default:
		err = ErrInvalid
	}
	// r.Identity.Evidence.Principal is bound here or err is set (§3.1); a
	// re-authentication with step.Context set replaces the context's evidence (§3.8).
	return s.logon(step, r, err) // one log line per attempt, no credential (§4.3)
}

func (s *Server) kerberos(ctx context.Context, st *State, step SignInStep) (SignInResult, error) {
	// st.keys: imported keytab versions plus keys derived from the machine
	// password for the computer account's names, by kvno (A3, E7); AES only (A4).
	t, auth, err := s.krb.Verify(step.Kerberos, st.keys, step.Service) // gokrb5, PAC check off (D4)
	if err != nil {
		return SignInResult{}, err // skew, replay cache, DES or RC4: ErrLogonFailure
	}
	pac, err := pac.Verify(t, t.Key) // server checksum under the key that decrypted the ticket, of its pinned type; PAC_CLIENT_INFO (D4, E5)
	if err != nil {
		return SignInResult{}, ErrLogonFailure
	}
	p, err := s.mapKrb(ctx, st, t.CName, pac) // §4.2 steps 1, 2, 4 (E5); step 3 the directory's (E6)
	if err != nil {
		return SignInResult{}, err
	}
	return SignInResult{
		Identity: proved(ProofTicket, t.CName, p, pac.SIDs, pac.DenyOnly, t.EndTime),
		// Session is the authenticator's subkey, else the ticket's session key
		// (RFC 4121 §2), kept whole: SMB takes 16 or 32 bytes of it. The AP-REP
		// carries no subkey (O3).
		Keys: Keys{Session: subkeyOr(auth.Subkey, t.DecryptedEncPart.Key), APRep: s.krb.APRep(t, auth /* no subkey */)},
	}, nil
}
```

**Resolution per share** (RFC 18 §6.1, D2). Admission owns the one caller cache (§7.1); identity
keeps none.

```go
// internal/vfs admission, step 4 (RFC 17 §4.9).
key := callerKey{id.Key(), pol, narrowed, clientIfRuled, 0} // single flight without the serial (A21)
if c, ok := s.cache.Get(key.at(s.deps.Identity.Current())); ok && s.clock.Now().Before(c.Fresh) {
	return c, nil // served only under the State it was resolved under
}
ch := s.callers.DoChan(key, func() (any, error) { // single flight per key (§7.1)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resolveBound) // not the first caller's ctx
	defer cancel()
	return s.deps.Identity.Resolve(ctx, id, pol, narrowed) // stale while it ran: once more, served (§7.2)
})
select { // each waiter keeps its own deadline
case r := <-ch:
	c, err = r.Val.(*Caller), r.Err
case <-ctx.Done():
	return nil, ctx.Err()
}
if err == nil && !c.Fresh.IsZero() && c.Built == s.deps.Identity.Current() {
	s.cache.Add(key.at(c.Built), c) // under its own Built, never the serial read before resolving
}

func (s *Server) Resolve(ctx context.Context, id Identity, p metadata.SharePolicy, ro ReadOnlyCause) (*Caller, error) {
	st := s.state.Load() // read before any store read (§7.2)
	c := &Caller{Built: st.Serial} // the loaded State's own serial, never a second load (A21)
	if err := id.consistent(); err != nil { // a forwarded identity inconsistent with itself: ErrInvalid (§2.6), first
		return nil, err
	}
	m, err := s.mapProof(ctx, st, id) // 1. map: evidence's bound principal; Claimed is
	if err != nil {                   //    ErrAccess (§4.3); Secret with NTLM off refused (§3.5)
		return nil, err
	}
	c.Mapped, c.Principal, c.Group = m, squash(p, m, id.Proof), group(p, m, id) // 2. squash (§6.2)
	c.Groups, c.DenyOnly, c.Fresh, err = s.groups(ctx, st, c.Principal, id.Evidence) // 3. (§6.3)
	if err != nil {
		return nil, err // incomplete closure: ErrUnavailable
	}
	c.Access, c.ReadOnly = grant(p, c, ro) // 4. (§6.4)
	c.Authenticated, c.Admin, c.Privileged = flags(id, c, p) // 5. (§6.5)
	return c, nil
}
// A cached Caller whose Built is not Current() is neither stored nor served, so
// a PGEN raise reaches every node within a second, and one with a zero Fresh is
// never stored; a call whose own resolution went stale resolves once more and
// is served that (§7.2).
```

**Directory and machine account** (RFC 18 §3.5, §5; A3, D8). `Find` reads the directory through its
cache; join and rotation are kinds of RFC 23's runner, whose routes #4050's A5 adds (§6 O5).

```go
func (s *Server) Find(ctx context.Context, sp Spelling, o FindOpts) (metadata.Principal, error) {
	if !s.directoryOwns(sp) { // a SID of the directory's domain asks the directory first (§4.4)
		return s.principals.BySpelling(ctx, sp)
	}
	e, err := s.dircache.Get(ctx, sp) // TTL, single flight, stale grace; errors never "not found" (§5.2–§5.4)
	if err != nil || !o.Mint {
		return metadata.Principal{}, orUnknown(err)
	}
	return s.mint.Directory(ctx, e) // minted once, in this call's one batch with one raise (§4.1, A11, E6)
}

// Runner kinds (D8, E7): a step.Step and a step.Progress each, from
// internal/node/step (RFC 23's plan's epic 3, D7), called by RFC 23's runner
// with the operation, its parameters and op.Step, the cursor its last
// committed turn answered. A turn answers StepResult{Next, Done, Result, End}:
// Next is recorded as op.Step, and End writes in the transaction that ends the
// operation, so both commit or neither does. The parameters (online or
// offline, takeover, ou, dns_host_name, the handed-over password's Secret
// reference) are the operation's; the administrator credential is not, and
// lives only in this node's memory for the join, held by HoldJoinCredential
// (D8, RFC 18 §3.5).
func (s *Server) JoinStep(ctx context.Context, op entity.Operation) (step.StepResult, error) {
	switch n := stepOf(op.Step); n {
	case 0: // pin one DC for every later step and a resume (RFC 18 §3.5); unanswered for an hour: fail, naming it
	case 1: // online: seal the password, a Secret version (RFC 13 §7), before the DC sees it
		// offline: the API's sealed version, refused unless marked HandedOver; verify it, recording the
		// pinned DC's kvno with the step, and the AES bits;
		// report the names, sPNMappings' included, the owner and any delegation attribute (RFC 18 §3.4, §3.5)
	case 2: // online: create the account, cifs/ and host/ names, 0x18 (A4); skipped if the pinned DC
		// already accepts the sealed version; "could not ask" retries, never reads as "no";
		// no credential in memory (a restart, another node) and none accepted: fail, naming it
	case 3: // online: done; End writes identity.netbios_name, upper-cased, [A-Z0-9-], at most 15 bytes
		// (A2, A10), and Installation.Join's Joined, with the operation's end;
		// offline writes them after its second rotation is confirmed, at the end of the default branch
		if !offline(op) { // Next kept, so JoinProgress reads a finished join's last phase
			return step.StepResult{Next: stepBytes(n + 1), Done: true, End: s.joined(op)}, nil
		}
	default: // offline only: rotateMachinePassword's steps twice, so the join is done once the second is confirmed
		rotated, err := s.rotateStep(ctx, op, n)
		if err != nil {
			return step.StepResult{}, err // retried: the runner commits nothing, so op.Step stays; a *apiv1.Problem fails the join
		}
		if rotated { // the second closing rotation's confirm read step 1's kvno plus two at a DC accepting
			// its version; any other number failed the join in rotateStep (RFC 18 §3.5, A17)
			return step.StepResult{Next: stepBytes(n + 1), Done: true, End: s.joined(op)}, nil
		}
	}
	return step.StepResult{Next: stepBytes(n + 1)}, nil
}

// JoinProgress reads the join's phase from op.Step; the other kinds' progress
// functions have the same shape.
func (s *Server) JoinProgress(ctx context.Context, op entity.Operation) apiv1.Progress

// rotateMachinePassword's steps, in RFC 18 §3.5's order:
//   wait until every node reports the previous version (§4.3: this node);
//   seal, tagged with one DC's kvno plus one, skipped if the current version
//   already carries that tag unconfirmed (a resume after the seal committed); wait applied;
//   set at that DC, skipped if it already accepts the sealed version;
//   confirm: that DC must accept the sealed version (else failed, naming it), then its kvno is read
//   against the tag, never changed: a mismatch is reported and counted (A10, A17);
//   set or confirm unanswered for an hour: failed, naming the DC, its sealed version kept;
//   done at the confirm: an offline join joined, identity.netbios_name written,
//   Installation.Join.LastRotation written, machine_password_rotation_failed cleared;
//   then prune the previous version once the retention passes (A3), changing none of those.
// Node condition machine_account_unhealthy while this node's channel fails to
// every DC (cleared by a channel set up); installation condition
// machine_password_rotation_failed derived from Installation.Join.LastRotation
// (cleared only by a rotation completed) (RFC 18 §9.2, A17).
```

**The API sign-in interface** (RFC 18 §8.1). The API calls identity directly; a password set
writes both sealed versions and both references in one `Write` (A5, D3).

```go
p, err := ids.Lookup(ctx, name)           // the principal the API counts before checking (#4050's A7)
err = ids.VerifyPassword(ctx, p, password) // that principal's password; ErrLogonFailure alike for every refusal
u, err := ids.Account(ctx, p)             // per call, under the generation (§7.2)

// A password set (RFC 23 §3.5).
h, err := identity.NewHashes(u, password, ntlm) // ntlm: NTLMSetting{On, Generation} as read; pure: NT hash only while on
// Seal wraps the next version and returns RFC 16's Secret, writing nothing;
// both are committed inside the Write below, so a refused write stores neither.
pw, err := secrets.Seal(ctx, storage, entity.SecretPassword, owner(u, "password"), u.Password, h.Password, secrets.Meta{}) // under storage (A5)
if err != nil {
	return err
}
var nt metadata.Secret
if h.NTHash != nil {
	if nt, err = secrets.Seal(ctx, protocol, entity.SecretNTHash, owner(u, "nt_hash"), u.NTHash, h.NTHash, secrets.Meta{}); err != nil { // under protocol (A5)
		return err
	}
}
// The conditional write is #4050's Write, RFC 16 §3's one API transaction:
// a tracked read of identity.ntlm, refused if its generation moved (§3.5), so
// no NT hash lands after NTLM-off's deletion has scanned past its user. An
// expect conflict on either PutSecret is ErrConflict: the caller seals again.
err = store.Write(ctx, meta, func(tx entity.ControlPlaneTx) error {
	s, _, err := tx.Setting(installation, "identity.ntlm") // tracked read
	if err != nil || s.Generation != ntlm.Generation {
		return orConflict(err)
	}
	// Both new versions are put and every version below each pruned at once
	// with tx.PruneSecret (RFC 23 plan's R37).
	if err := tx.PutSecret(pw, pw.Version-1); err != nil {
		return err
	}
	if err := tx.PruneSecret(pw.ID, pw.Version); err != nil {
		return err
	}
	u.Password, u.NTHash = pw.ID, entity.SecretRef{}
	if h.NTHash != nil {
		if err := tx.PutSecret(nt, nt.Version-1); err != nil {
			return err
		}
		if err := tx.PruneSecret(nt.ID, nt.Version); err != nil {
			return err
		}
		u.NTHash = nt.ID
	}
	// With no new NT hash the account names none, and the old password's is
	// left to the NT-hash deletion turning NTLM off starts, which drops every
	// secret of that kind; with NTLM on NewHashes derives none only for an
	// account holding no uid, which never held one.
	return tx.PutUser(u, u.Generation, entity.Alloc{})
})
```

## 5. The epics in detail

### Epic 1 — The contract and the server's surface ⛔

**Epic 1 estimate: 6 subtasks, 6 man-days.**

This epic freezes the identity contract and the server every later epic fills in.

**Owns:** RFC 18 §2.6 and §2.7, as declarations; RFC 18 §3.1, §4.1, §6.1 and §8.1's interfaces.

**Done when:**
- `pkg/identity` and `internal/identity` compile, the server's bodies stubbed behind final
  signatures;
- `pkg/vfs` aliases the moved types, and every importer builds;
- RFC 18 ID11 holds by RFC 20's import test, with no adapter importing either identity package.

**Expected content:**
- Move the value types into `pkg/identity` (RFC 18 §2.7), and alias them in `pkg/vfs`.
- `ErrLogonFailure` and `ErrUnknownPrincipal` in `vfserr`, as RFC 17 §4.3's rows (A12) list them,
  added to `pkg/vfs/errors.go`'s `Errors()` and the list in `errors_test.go`; RFC 20 §4.5's
  adapter rows for them are O3's and the RFC 21 plan's (§6.1).
- The interfaces of RFC 18 §3.1, §4.1, §6.1 and §8.1 (without `TokenVerifier`), and `NewHashes`'s
  signature.
- `internal/identity`'s `Deps` (the store, the clock, the logger, the registry), `New`, `Apply`,
  `Start`, `Stop` and `State`.
- `vfs.Deps.Identity`, `Auth` and `Names`.
- The import test's rows for the two identity packages.
- `internal/identity/**` added to the `e2e/kerberos` cell's `paths:` in `test/suites.yaml`, whose
  globs do not cover it.

### Epic 2 — Principals and accounts

**Epic 2 estimate: 8 subtasks, 13 man-days.**

The store mints principals and allocates their IDs once. Spellings map both ways. An account's
password and NT hash are derived, sealed and checked.

**Owns:**
- RFC 18 §2.1 to §2.3; §2.4's API-only accounts; §2.5's group records;
- RFC 18 §4.1, §4.4 and §4.6;
- RFC 18 §3.5's NT-hash rules and NTLM-off deletion;
- RFC 18 §8 and §8.1;
- RFC 16 §3's `Minter`; RFC 16 §2.3's `User` fields (A5's two references), root's fixed ID
  and the `Machine` kind.

**Done when:**
- RFC 18 ID2 and ID3 hold;
- RFC 18 §10's row "name case" passes, with names that differ only under Unicode case folding;
- `NewHashes`'s table test, from RFC 18 §10's **Unit** paragraph, passes;
- `FuzzSID` runs in `unit`;
- RFC 16's suite covers the `Minter`'s allocation.

**Expected content:**
- The `Minter`'s batched `Create` (RFC 16 §3, A11): every record of one batch in one transaction, on
  the `IDS‖` uid, gid and RID counters, drawn from `identity.id_range` inside it (D9, RFC 18 §2.3),
  with one `PGEN` raise per batch and the whole batch refused on `ErrExist`, and a record the
  batch writes without its name-index row when its caller says the name is held (RFC 18 §4.1).
- Root and anonymous among the well-known principals (RFC 18 §2.1): root's fixed ID added to
  `entity`'s, whose `WellKnown()` accepts only `0x01` to `0x0C` today.
- The `Machine` principal kind, which `entity.PrincipalKind` lacks today, and its record, for epic
  5's mints (RFC 16 §2.3); `User.Email` is RFC 23's plan's epic 2's.
- The installation's domain SID (RFC 18 §4.4) and name uniqueness under simple Unicode case folding
  (RFC 18 §4.6, D9).
- `Spell` and `Find` over the stored schemes and the qualified name, with `FindOpts.Mint` set only
  for a proof of `Secret` or above (RFC 18 §4.1, §4.6).
- `NewHashes`, `PasswordHashes` and `NTLMSetting`, and the two sealed secrets (D3, A5).
- `Lookup`, `VerifyPassword` and `Account` (RFC 18 §8.1, `Lookup` from #4050's A7), so the principal the API
  counts is the one whose password is checked, with D10's parameters and bound.
- `Deps.Secrets` and the settings in `State`, the first epic that reads them (§1.3).
- NTLM-off's deletion of every NT hash, as the `identity.nt-hash-delete` runner kind (D8), scanning
  `Secret`s of kind nt-hash rather than users' references; a password set that wraps both hashes
  through #4059's `Seal` before its `Write` and puts them with `tx.PutSecret` inside it, so a write
  the `identity.ntlm` condition refuses stores no NT hash (RFC 18 §3.5); and
  a password set's pruning of the previous NT hash version through #4059's `Prune`. The refusal of
  `identity.ntlm` turned on before a deletion has completed, and the state it reads, are RFC 23
  §4.1's, the rule's one owner, which #4050's epic 4 builds and its epic 7 tests (RFC 18 §3.5,
  A17, A18); this epic's deletion reports its completion as that state needs.
- `identity.ntlm` and `identity.netbios_name` declared, the first epic that reads them: the deletion
  reads the one, the `qualified` spelling (RFC 18 §4.6) the other.
- A local name holding `@` or `\` refused (RFC 18 §4.6).

### Epic 3 — Resolution

**Epic 3 estimate: 7 subtasks, 12.5 man-days.**

Admission resolves every call through identity's `Resolver`, and its caller cache keys on the whole
proof.

**Owns:** RFC 18 §2.5's closure and cap, §3.7's resolution half, §6.1 to §6.5, §7.1 and §7.2.

**Done when:**
- RFC 18 ID1 (two identities sharing a uid get different proof keys and never share an entry), ID5
  (a store error injected during resolution refuses, never anonymous), ID8, ID10 and ID14 (a `none`
  grant refuses where a group grant would admit) hold at the resolver's layer;
- RFC 18 §10's rows "in-flight disable", "one serial per `State`", "steady raises" and "group cap"
  pass, and "forwarded identity"'s unit row;
- RFC 18 §7.1's "whole value" rule holds by a reflection test: changing each field of `Identity` and
  `Evidence` in turn, a deny-only SID moved into `SIDs` among them, changes `Key()`, and changing
  each input of `callerKey` changes it, so a field added later fails the test until the key covers
  it;
- resolution's five steps pass RFC 18 §10's **Unit** table over proof kind, squash, grant and no
  file spelling;
- the §1.4 scenario assigned to epic 3 passes.

**Expected content:**
- `admit/resolve.go` moved into `identity.Resolver` (D2), with proof kinds `Secret` and `Ticket`,
  and `Claimed` refused (§4.3 above).
- Squash, with the order that follows the proof (RFC 18 §6.2).
- The group closure, its cap and deny-only principals (RFC 18 §2.5, §6.3).
- Grants and the flags (RFC 18 §6.4, §6.5).
- Every `Secret` identity refused while `identity.ntlm` is off (RFC 18 §3.5, reason `ntlm_off`).
- The `State` and its generation, applied under `Apply` (RFC 18 §2.6, §7.2).
- `Identity.Key()` and admission's caller cache keyed as RFC 18 §7.1 says, with single-flight misses
  run on a context detached from the first caller's and bounded by RFC 18 §5.1's bound, each waiter
  keeping its own deadline (`DoChan`), so one client's disconnect fails no other; a resolution made
  stale while it ran handled as RFC 18 §7.2 says (A12).
- `vfs`'s `Spell` and `Find` routed to `Names`.
- A benchmark of 10⁴ warm callers on 25 shares with `PGEN` raised once a second, measuring store
  reads per second and p99, the evidence RFC 18 §7.2's `ponytail:`, emptying the cache on each raise, waits on (A11).

### Epic 4 — Local NTLMv2 sign-in

**Epic 4 estimate: 6 subtasks, 8 man-days.**

`SignIn` verifies NTLMv2 against a local NT hash and binds the evidence to its principal.

**Owns:** RFC 18 §3.1, §3.5's local half, §3.6, §3.7's sign-in half for NTLM, and §3.8 (but
expiry).

**Done when:**
- RFC 18 ID12 holds at identity's layer: a `SignIn` with `step.Context` set replaces the context's
  evidence, a failed one ends it; §10's "re-authentication" row is epic 9's, over SMB;
- RFC 18 §10's rows "NTLM MIC" (its local half), "NTLM domain" (its local and refusal halves),
  "logon throttle" (for a local user, its spelling variants included) and "disabled and deleted
  local sign-in" pass, the cryptography
  checked against MS-NLMP §4.2.4's published vectors;
- `vfs.Service`'s `SignIn` answers an NTLM step.

**Expected content:**
- NTLM messages built from MS-NLMP's published vectors for the tests, including a MIC over exact
  NEGOTIATE, CHALLENGE and AUTHENTICATE bytes.
- Domain routing (RFC 18 §3.5's table, its local and refusal rows, the refusal counted
  `unknown_domain`), against `identity.netbios_name` (A2), ASCII letters folded (A8), with the
  alternate-suffix `decision:` note.
- NTLMv2 verification in constant time, with the same work for an unknown name, which is new, since
  `develop`'s `session_setup.go` falls back to guest; the verification itself lifted from
  `develop` (rule 7); an `NtChallengeResponse` of 24 bytes refused before any check, local or
  pass-through (RFC 18 §3.5).
- The MIC, key exchange and the session key returned in `Keys`.
- The throttle, keyed as RFC 18 §3.1 says (A12), and the logon events (§4.3 above).
- `Deps.Logons` and the tracer, the first epic that reads them (§1.3).
- Anonymous and guest sessions (RFC 18 §3.6), re-authentication (RFC 18 §3.8), and `vfs`'s `SignIn`
  routed to `Auth`.

### Epic 5 — Kerberos and the PAC

**Epic 5 estimate: 10 subtasks, 21.5 man-days.**

`SignIn` accepts AES Kerberos tickets for the keytab's service names, verifies and binds the PAC, and
mints machine principals.

**Owns:** RFC 18 §2.4's machine principals, §3.3 (the imported keytab, A4), §3.4, §3.7's sign-in
half for Kerberos, §3.8's `Expires` value (the refusal past it is the adapter's, A21), and §4.2
steps 1, 2 and 4.

**Done when:**
- RFC 18 §10's rows "PAC", "replay", "clock skew", "service name", "ticket addresses", "keytab
  rollover" and "AES only" pass;
- in `integration/ad-dc`, alice signs in with an AES ticket the fixture's Samba domain controller
  issued for an imported `cifs/` name, and her caller holds the PAC's groups, as v1's
  `TestADGroupSIDsFromPAC` checks today;
- `FuzzPAC` and `FuzzAPReq` run in `unit`, seeded with the captured PACs.

**Expected content:**
- A test-PAC builder signing with the test realm's keys (D4), and PACs captured from the Samba
  fixture, committed with their keys as `testdata`, so the verifier and the builder are not the
  only reading of MS-PAC; their newer buffer types (`PAC_ATTRIBUTES_INFO`, `PAC_REQUESTOR`) pass
  the unknown-type handling.
- The fixture's Kerberos part (§1.4), first, about 2 man-days: the imported service names on an
  account of their own rather than on Administrator, set AES-only (A4), and a script that
  regenerates the captured PACs. Its TLS part is epic 6's and its join part epic 7's; whichever of
  the three lands first takes `integration/ad-dc` out of the plan job's filter in
  `.github/workflows/tests.yml`, so no epic waits on another for its fixture.
- The keytab's `State` field, the first epic that reads it (§1.3).
- The keytab through `Apply`, its key versions as `gokrb5` holds them, and its rollover (RFC 18 §3.3),
  whose last step prunes the previous version through #4059's `Prune` once the retention passes
  and, with that prune, makes RFC 13 §7's report that the old key may be revoked at its service,
  the domain, as #4059's epic 4 says the owner of each kind with a service does.
- AES only: DES and RC4 tickets refused (A4).
- AP-REQ verification on `gokrb5` with its PAC check off, the PAC's server checksum verified here
  under the key that decrypted the ticket, never any other held key, of RFC 18 §3.4's pinned type
  (D4); the clock skew and the replay cache lifted from `develop` and held as RFC 18 §7.3's row
  says; and a ticket's addresses checked as RFC 18 §3.3 says.
- PAC verification, the server checksum over the raw bytes (D4), `FuzzPAC` seeded with a PAC that
  repeats its logon-information, client-information and signature buffers, `PAC_CLIENT_INFO`
  compared with the ticket, binding to the record, SID filtering,
  and deny-only SIDs carried apart (RFC 18 §3.4).
- Kerberos names mapped by RFC 18 §4.2 (step 3 is epic 6's), step 2 skipped in the directory's
  realm, whatever its schema, where a ticket without a PAC is refused, counted `no_pac`, unless the
  record's `require_pac` is false (RFC 18 §3.4, A16, A17).
- A `krb` row linked for a SID: a machine's mint stores its PAC's user SID, an operator's link in
  the directory's realm the SID the directory holds for the name, and the PAC binds to it for a
  record the row selected (RFC 18 §4.2, A17).
- Machine principals minted on first sign-in (RFC 18 §2.4).
- `Evidence.Expires` set from the ticket's end time (RFC 18 §3.8); refusing a call past it, and
  letting the release calls through, is the adapter's (RFC 20 §4.4, A21).
- `Keys.Session` as RFC 4121 §2's context key, with a test for an AP-REQ whose authenticator holds
  no subkey: the session key is the ticket's.

### Epic 6 — The directory

**Epic 6 estimate: 8 subtasks, 22 man-days.**

Identity reads users and groups from Active Directory over verified TLS. It caches the answers with a
stale grace, and mints each directory principal once.

**Owns:** RFC 18 §5.1 to §5.4; §5.5's SMB rows; §4.2 step 3; §4.1's directory mints; §3.5's rule
that `identity.netbios_name` and the directory's NetBIOS domain differ; §7.3's directory rows.

**Done when:**
- RFC 18 ID4 and ID9 hold;
- RFC 18 §10's rows "stale grace", "directory TLS", "one query per key" (through
  `identity_directory_lookups_total`), "exact queries", "SID-less directory", "NetBIOS name and
  domain", "name held at mint" and "mint burst" pass, the last in `unit` on the injected clock,
  through epic 3's `Resolver`;
- RFC 18 §10's row "root" passes its directory clause;
- the directory's suite passes against the in-memory directory in `unit` and against real AD in
  `integration/ad-dc`.

**Expected content:**
- v1's LDAP provider lifted into `internal/identity/directory`, and extended as D6 says.
- The directory cache: TTLs, single flight, the stale grace, errors never cached as "not found",
  names folded in its key, and in-grace entries served without a query while this node's
  `directory_unreachable` is raised, a miss refused at once, one probe in 10 seconds (RFC 18 §5.2,
  §5.3, A16, A17).
- Renames that give a name up at once, and ask the directory about a directory principal holding
  the new name, so a swap resolves, the holder giving it up only on a definite answer, and one
  answer's renames committed with one principals-generation raise (RFC 18 §5.1, row "name swap",
  A16, A17).
- An `ad` directory record's realm refused when it holds a lower-case ASCII letter, and the
  record's `require_pac` field (RFC 18 §5.1, A17).
- Minting directory users and groups from the first answer, with renames and disables following the
  entry, in batches as RFC 18 §4.1 says, its re-runs and a held name included (A11, A12).
- Kerberos names resolved through the directory (RFC 18 §4.2 step 3), and a SID of the directory's
  domain asked of the directory first, minted only with `FindOpts.Mint` (RFC 18 §4.4).
- The directory's domain SID read from its domain object by each new client (RFC 18 §5.1, A8).
- `identity.directory` declared as a section of its own through #4059's `pkg/settings`, each field
  of the record a key, the whole section written by `admin` only (RFC 13 Appendix B, #4059's A1),
  and a test on this real section that an `operator`'s first put and later change of any key is
  refused and an `admin`'s passes.
- The `identity.directory` validator, refusing a NetBIOS domain equal to `identity.netbios_name`,
  and `identity.netbios_name`'s refusing the record's, each a tracked read of the other (RFC 13 §6,
  A8).
- A test call that binds and looks up one entry, which epic 7's `test-directory` kind wraps (D8).
- The `directory_unreachable` condition, node-scoped (A17).
- RFC 18 §5.1's bound on one sign-in's or resolution's identity work, which its "directory
  deadline" row checks (run by epic 8).
- A PAC's SIDs looked up in pages, many SIDs per query, never one query each, so a PAC of 1 024
  SIDs costs a few round trips and fits that bound at WAN latency.
- In-flight directory queries capped per node (§4.3 above), so an outage holds a bounded number of
  calls, each ending at that bound.
- Benchmarks of a cold resolution of a user in 300 groups, alone and as 50 concurrent first
  sign-ins, through the delaying fault wrapper at 5 ms per query, a LAN domain controller's order
  of latency, and at 20 and 50 ms, a branch office's, with a PAC of 1 024 SIDs, each measuring
  latency (O8).
- The in-memory directory, evaluating RFC 4515 filters (D11), and its conformance suite with the
  rows RFC 18 §10's "Where the in-memory ones stand in" lists.
- The fixture's TLS part (§1.4): Samba's generated CA exported as the record's trust root, and the
  domain controller reached by a fixed host name its certificate's SAN matches, on a Docker network
  rather than published ports, so no test sets `InsecureSkipVerify`.

### Epic 7 — NETLOGON and the machine account

**Epic 7 estimate: 13 subtasks, 32 man-days.**

NTLM sign-ins of directory users pass through to a domain controller over the installation's secure
channel. The installation joins the domain, online or offline, and rotates its machine password with
the keytab derived from it.

**Owns:** RFC 18 §3.5's pass-through half and the machine account (A3); §3.3's derived keytab;
§3.7's sign-in half for pass-through.

**Done when:**
- RFC 18 §10's rows "pass-through", "NTLM domain" and "NTLM MIC" (their pass-through halves),
  "logon throttle" (the domain controller's count), "derived keytab", "online join", "offline join"
  and "machine account health" pass, and "derived keytab" also in `integration/ad-dc`, since the
  in-memory domain controller agrees with whatever salt and key version number are written;
- the NETLOGON wire rows "rogue domain controller", "zeroed secure channel reply" and "NETLOGON
  wire" pass in `integration/ad-dc` only, through the fault wrapper around the client's connection (D11);
- the NETLOGON reply decoder's fuzz target (rule 2) runs in `unit`;
- the domain controller's suite passes in `unit` and in `integration/ad-dc`;
- the §1.4 scenario assigned to epic 7 passes in `integration/ad-dc`.

**Expected content:**
- D5's spike against the Samba fixture, first, before the epic is broken down: `ncacn_ip_tcp`
  with schannel, and whether Samba applies `sPNMappings`; if the transport fails, D5's named-pipe
  fallback.
- `internal/auth/netlogon` moved to `internal/identity/netlogon`, and hardened as D5 says.
- `NetrLogonSamLogonEx` pass-through, as RFC 18 §3.5's pass-through row says (D5), under D5's
  semaphore, with a test of 11 concurrent pass-throughs against a delayed domain controller: the
  11th answers `ErrUnavailable` by its deadline.
- Domain-controller discovery from DNS, lifted from v1, or the directory record's explicit address
  and DNS server (A3).
- The online and the offline join as the `join-domain` runner kind (D8), to RFC 18 §3.5 and its rows
  "online join" and "offline join", the online one's `ou` and `dns_host_name` included, the
  offline one refusing a version the API sealed without `HandedOver`, and each reporting the
  object's owner and delegation attribute (A12); `HoldJoinCredential`, keyed on the operation ID
  the API's route picks before its `Write` (D8).
- `resolve-principal` and `test-directory` as runner kinds wrapping epic 6's `Find` and test call
  (D8).
- The machine password's versions in identity's `State` (RFC 18 §2.6), applied as RFC 18 §2.6's
  table and §3.5 say for a version marked `HandedOver` (A8).
- The keys of the names the computer account holds, with every service `sPNMappings` maps to `host`
  on each host name its `servicePrincipalName` holds a `host/` name for,
  derived from the machine password as RFC 18 §3.3 says, beside the imported keytab epic 5 loads
  for every other name.
- A probe before every set, accepting on a verified server credential; a confirm that fails unless
  the controller accepts the sealed version, and otherwise completes on a mismatch and reports and
  counts it; a failed join keeping the versions it sent to a controller, at most two; and the
  offline join's two closing rotations, the second confirmed only at the number recorded at the
  verify plus two (RFC 18 §3.5, A16, A17).
- The password rotation as a resumable runner kind, to RFC 18 §3.5 and its rows "derived keytab"
  and "machine account health" (§4.3 above), sealing through #4059's `Seal` with
  `secrets.Meta{KeyVersion}` (O9); its last step pruning the previous password version through
  #4059's `Prune` once RFC 18 §3.3's retention passes and, with that prune, making RFC 13 §7's
  report that the old password may be revoked at its service, the domain, as #4059's epic 4 says
  the owner of each kind with a service does.
- The join's state and the last rotation on the `Installation` record's `Join` (RFC 16 §2.3), the
  installation condition `machine_password_rotation_failed` derived from it, and the channel's
  health as the node condition `machine_account_unhealthy` (RFC 18 §3.5, §9.2, #4050's A5, A17).
- The in-memory domain controller, standing in above the NETLOGON client (D11), and its
  conformance suite with the rows RFC 18 §10's "Where the in-memory ones stand in" lists.
- The fixture's join part (§1.4): no pre-created `dittofs$` whose password resets at each start,
  so the online join's existing-account refusal can be tested; an account pre-staged for the
  offline join; a fixed RPC port range for NETLOGON on `ncacn_ip_tcp`; the fault wrapper around the NETLOGON client's connection that the wire rows tear
  and alter replies through (D11).
- The machine password's `State` field, the first epic that reads it (§1.3).
- The guides rewritten for the join (§1.1's table): `identity.md`, `windows-ad-setup.md`, `smb.md`
  and `security.md`, and identity's own section added to `configuration.md`, which #4059's epic 2
  owns (its O8). They name the ports a firewalled site opens to each domain controller: 135 for
  the endpoint mapper and the controller's dynamic RPC range for NETLOGON on `ncacn_ip_tcp` (D5),
  where v1's named pipe needed 445, besides 88 and 636 (from memory, checked by D5's spike). They
  tell the operator to keep an offline-joined
  account's creator off the network path while the join runs and to transfer the computer
  object's ownership after a join (RFC 18 §3.4's decision), AES only (`0x18`) and the derived
  keytab (A3, A4).
- The `integration/ad-dc` cell's identity rows (the two suites and the scenario) on the new code; the
  rows that drive a server stay RFC 23's plan's.

### Epic 8 — Integration

**Epic 8 estimate: 5 subtasks, 10.5 man-days.**

Identity runs inside the node, and the rows that need several middle epics together run here.

**Owns:** RFC 18 §2.6's composition and reconfiguration; RFC 18 §9.2 as a whole.

**Done when:**
- RFC 18 ID6 holds: an `S-1-5-32-544` in a test PAC for a non-admin sets no `Admin`;
- RFC 18 §10's rows "admin needs proof" (its Kerberos-name and PAC halves), "PAC bound to the
  record", "disabled directory account", "directory deadline", "mint conflict", "deny-only lookup
  error", "no local password for a directory user", "NTLM without a domain controller" and "NetBIOS
  name while joined" pass;
- the secret-free capture test below passes;
- "NTLM off"'s password-set half passes in-process, and its turn-back-on refusal through #4050's
  settings route (A13), as §1.4 says;
- `node.New` builds identity and hands it to `*vfs.Filesystem` and the API, and reconcile hands each
  new `State` to `Apply`;
- the §1.4 scenario assigned to integration passes.

**Expected content:**
- Identity composed in `node.New` (RFC 23 §2.1), with the keytab, the machine password's versions,
  the directory record and `identity.ntlm` in each `State`; the keytab's versions current first, as
  E5's key ring assumes, which a test asserts.
- The `identity.*` section listed in the node's settings table; each setting is declared through
  #4059's `pkg/settings`, with its default and validator, by the first epic that reads it:
  `identity.id_range`, `identity.ntlm` and `identity.netbios_name` in epic 2,
  `identity.directory`, its domain controller address and DNS server among its fields, and
  `identity.directory_stale_grace` in epic 6.
- The cross-epic rows above, on the in-memory directory and domain controller.
- The `machine_account_unhealthy` and `machine_password_rotation_failed` alert rules (RFC 25 §3.9,
  §7).
- An SMB sign-in by a user created through the API, run in-process.
- One test that captures every log line, logon line and stored operation record across a local and
  a pass-through sign-in, an online and an offline join and a rotation, the online join's request
  body included, finds no idempotency record for a join (#4050 keeps none), and finds in none of them a password, NT hash, key,
  session key, the administrator credential or a user's e-mail address (RFC 18 §2.2, §3.1, §3.5).
- The Tier 2 halves §1.4 lists as needing no adapter, run in-process: "NTLM off"'s password set
  held across the change, and its turn-back-on refusal through #4050's settings route.

### Epic 9 — E2E green 🔀

**Epic 9 estimate: 10 subtasks, 12.25 man-days.**

Broken down in [`rfc-18-identity-epic9.md`](rfc-18-identity-epic9.md), ahead of S3.

This epic waits for an SMB adapter serving through the node (S3).

**Owns:** RFC 18 §10's Tier 2 rows, their SMB halves.

**Done when:**
- RFC 18 ID7 and ID13 hold;
- RFC 18 §10's rows "no map to guest", "squash drops SIDs", "squash order follows the proof" (its
  Kerberos half), "disable takes effect" (its SMB half), "binding", "re-authentication", "deny-only
  SIDs", "no file spelling" (its SMB half), "`none` is stored", "NTLM off" and "anonymous lookup"
  pass over SMB, in `unit`'s Tier 2;
- an AP-REQ for a ticket an MIT KDC issued, captured in `integration/kerberos`, signs in through
  identity in `unit` on a clock pinned to its capture (epic 9's D3, pending the user's answer).

**Expected content:**
- The Tier 2 rows over SMB on the composed harness.
- An MIT KDC's ticket captured as a vector, in the `integration/kerberos` cell restored on
  `feat/storage-v2`: `test/suites.yaml`'s cell names a directory RFC 20's T1.1 deleted.
  `e2e/kerberos`'s `KDCHelper` builds from it too, but that cell runs no test on
  `feat/storage-v2`; RFC 22's plan's T16.4 fills it or removes it (epic 9's D1).

## 6. Risks and open points

- **O1. The roadmap epic** is #4078, beside #3984 (RFC 13) and #3985 (RFC 23); this plan's epic issues go under it.
- **O2. The deferred scope.** Each item waits for something:
  - the NFS side (`AUTH_SYS`, uid and gid mapping, owner strings, `ManageGIDs`, the mints a claimed
    uid triggers) waits for RFC 21's plan, with the RFC 18 §10 rows §1.4 lists;
  - `TokenVerifier` and RFC 18 §10's three token rows wait for OpenID Connect sign-in, which RFC 23's
    plan also defers;
  - the logon stream waits for RFC 25 §4 (§4.3 above).
- **O3. What RFC 22's plan (#3911) must settle**, raised in its review:
  - RFC 22's error table gains rows for `ErrLogonFailure` and `ErrUnknownPrincipal`, as RFC 20
    §4.5 requires, since `Spell` and `Find` return the second outside sign-in (§6.1);
  - its sign-in tests replace its scripted `SignIn` with `vfstest.Memory`'s, as RFC 18 §10's "Who
    stands in for what" and RFC 20 §4.4 say, once this plan's S2 lands;
  - `Keys` stays RFC 18 §3.1's, whose comment now states `Keys.Session`'s chain (A12), as SMB's
    `FullSessionKey` takes it (MS-SMB2 3.3.5.5.3);
  - two gaps that need an RFC 22 amendment there: the CHALLENGE's AV pairs (§4.1), `MsvAvTimestamp`
    among them and `MsvAvNbComputerName` equal to `identity.netbios_name` (A2), that name and the
    seam that hands `gss` it built by E7's T7.11 since #4625, as `vfs.Principals` and `config.SMB`
    carry none (that first gap is settled by RFC 22 §4.1 and `ServerNames`, RFC 17 §3.1, which
    RFC 22's plan's T4.2 adds in place of T7.11's read); and `lsarpc`'s
    `OpenPolicy`, `LookupSids` and `OpenPolicy3` (opnums 6, 15, 130, §5.2), which `develop` serves
    for `smbcacls` and Windows 11.

  - a tree kept across a guest or anonymous re-authentication: on a share whose `MinProof` is
    `None` and whose guest access is off, its new opens are decided for `Anonymous`, so everyone
    grants reach them (RFC 18 §3.6, RFC 22 §4.1's decision). Closing it means dropping such trees
    at a guest re-authentication, an RFC 22 change (§6.1).

  Settled by the RFCs, and raised on #3911 only for its plan to confirm: the `mechListMIC` is
  `gss`'s (RFC 20 §4.4), and an anonymous session holds no key (RFC 18 §3.6, RFC 22 §4.1).
- **O4. Settled:** RFC 23's plan (#4050) deletes `pkg/identity` whole in its epic 1 (its §1.1
  table); epic 6 lifts the LDAP provider from history (D6), and `internal/auth/netlogon` stays.
- **O5. Routes from RFC 23 (#4050).** #4050's A5 adds them, and that plan's epic 4 builds them:
  - `resolve-principal`, `test-directory`, `join-domain` (online and offline) and
    `rotate-machine-password` as RFC 23 §4.1 actions, each an operation with its own `OpKind`, the
    online join taking an explicit takeover of an existing account, `ou` and `dns_host_name` as
    parameters (RFC 18 §3.5);
  - the online join's route picking the operation's ID and calling `HoldJoinCredential` before the
    `Write` that creates the operation (D8), and the
    offline join's write sealing the password with `secrets.Meta{HandedOver: true}` (RFC 18 §3.5),
    as #4050's epic 4 does;
  - `identity.nt-hash-delete`, the `OpKind` NTLM-off's deletion runs as (D8), and the refusal of
    `identity.ntlm` turned on before one has completed, which #4050 names in RFC 23 §4.1 and its
    plan's epics 4 and 7; RFC 23 §4.1 is that rule's one owner, with `Installation.NTLMOff`, and
    RFC 18 §3.5 cites it (A17, A18);
    - RFC 23 §4.1 says only that the settings route enforces the rule, while RFC 18 §3.5 relies on
      every write path it guards. RFC 13 §2.4's "as the API would" covers a provisioning apply, but
      RFC 23 §4.1 should name the provisioning apply and a restore beside the settings route; a
      follow-up to RFC 23;
  - closed by #4050: the join's state stored on the `Installation` record's `Join` (RFC 16 §2.3,
    A17), which RFC 23 §3.5 now names, the secure channel's health a node condition (RFC 23 §2.4);
  - closed by #4050: the edit of a user's `krb` spelling storing the directory SID the link is made
    for, asked of the directory when written and refused when it cannot answer (RFC 18 §4.2, A17),
    which RFC 23 §3.5 now states;
  - a grant by name or SID as two calls, `resolve-principal`, which mints the principal in its own
    transaction, then `PUT /shares/{id}/grants/{principal}` by ID (RFC 23 §3.5, §4.3).

  #4050's A5 also settles the rotation's order, sealing before setting at the domain controller, as
  RFC 18 §3.5 orders it. A user's `krb` spelling (RFC 18 §4.2) is a field of the user,
  written by RFC 23 §3.5's edit, in the same epic. RFC 18 §3.5 now defines leaving the domain,
  `leave-domain`, after these epics were broken down: its runner kind is epic 7's, as the join's
  is, and its route and `dfsctl` command are the RFC 23 plan's, both tracked by #4515 (§6.1).
- **O6. One machine account, several nodes** (RFC 18 §12 item 2) is unmeasured, and matters only
  with a second node (§4.3 above).
- **O7. Estimates least certain.** Epic 7 depends on how much of v1's secure channel survives the
  hardening and on D5's spike; it rose by 6 man-days for the rules the fourth and fifth reviews
  added (the failed rotation's sealed version, the failed join, the guest refusal, `sPNMappings`,
  the owner's report), the fixture's join part and the spike, less the Kerberos client the
  `ncacn_ip_tcp` transport no longer needs; A17 adds 1 for the join's stored state, the second
  condition and the confirm's checks. Epic 5 rose by 2 for the fixture's Kerberos part, its one
  part of the Samba rework, each other part counted in the epic that owns it (§1.4), and by 0.5
  for the `krb` row's linked SID (A17). Epic 6 rose by 0.5 for A17's node-scoped outage and the
  rename's definite answer. Epic 6 depends on real AD's group nesting and on the
  filter-evaluating in-memory directory. Epic 4 fell by 1, since `develop`'s NTLM code it lifts is
  already tested on MS-NLMP's vectors.
- **O8. A cold sign-in's cost.** Settled by A11 and A12: a sign-in mints all its new principals in
  one batch with one `PGEN` raise (RFC 18 §4.1), so a user in 300 groups costs one raise, not 300,
  and a resolution those raises make stale is handled as RFC 18 §7.2 says. Epic 6's "mint burst"
  row and epic 3's "steady raises" test it in `unit`; epic 6's benchmarks measure latency only. A PAC's SIDs are looked
  up in pages (epic 6), and a directory error is never cached, where v1 kept one for 10 s; an
  outage is capped by RFC 18 §5.1's bound (A7, A12) and the per-node in-flight cap, tested with a
  delaying fault wrapper.

- **O9. What this plan needs from #4059's `pkg/secrets`**, frozen at its S1, which epic 2 waits on
  (§3.2). #4059 provides each, and its A2 states the shape in RFC 13 §7:
  - `Seal` taking the kind, the owner and a `secrets.Meta{KeyVersion, HandedOver}`, with
    `HandedOver` bound into the sealed value's additional data, for epic 7's rotation and offline
    join (RFC 18 §3.5, A10);
  - a read of every version in force, each opened with its number and `Meta`, as `secrets.Version`,
    for identity's `State` (RFC 18 §2.6), where `Resolve` returns only the current one;
  - no in-place correction of a sealed version: a key version number is never changed (A10).

  RFC 13 Appendix B's `identity.directory` row: this pull request and #4059 edited the same line,
  and this pull request's row, with `require_pac` and the lower-case realm refusal for an `ad`
  record only, is the one kept. #4059 merged it in that form, so `develop`'s row and this branch's
  are identical and this pull request no longer changes it.
- **O10. The upstream epics have no owner yet.** RFC 23's plan's epic 1 (S0, 16.5 man-days), its
  epic 2 (the principals generation), its epic 3 (the runner, 23 man-days) and its epic 4 (the
  domain's routes), and #4059's epics 3 and 4 (the write check, sealing) block this plan's epics as
  §3.3 says, and none has an epic issue or an assignee; the roadmap epics #3984 and #3985 hold none
  yet. Track A's long pole starts where the runner lands. Pending the owners those plans' epic
  issues name.
- **O11. Interop with a Windows Server domain controller** is unchecked: every real-AD row runs
  against Samba, and Windows differs where this plan is most exposed (`NetrLogonSamLogonEx`'s
  transport, the 2022 NETLOGON and Kerberos hardening defaults, an account staged in Active
  Directory Users and Computers with no encryption types and no service names, `sPNMappings`). A
  deferral (§6.1).

**RFC 20's ledger rows for identity.** Each row is one of [RFC 20's plan](rfc-20-adapters-plan.md)'s
deferral ledger (its §6.2), or, where the row names it, of the open points (§9) of RFC 20's
[epic 1 document](rfc-20-adapters-epic1.md).

| Row of RFC 20's plan's deferral ledger | Here |
| --- | --- |
| the authenticator: keytab, PAC, NTLMv2, NETLOGON, LDAP, consolidated as `internal/identity` | S2 (E3, E4), E5 to E7 |
| identity-mapping config, deleted by RFC 20's T1.1 | E3 (squash); uid and gid mapping not here: §6.1, RFC 21 plan (O2) |
| `pkg/auth`, `pkg/auth/kerberos`, `pkg/identity/kerberos` and `internal/auth/kerberos`, deleted by RFC 20's T1.1 for having no importer | E5, which lifts from `develop`'s history what rule 7 keeps of them: the replay cache and AP-REQ handling |
| the share-policy gates (epic 1's §9, its D23): flavor and Kerberos-level policy, the netgroup allowlist and root's admin bypass at the share gate, re-derived in `internal/vfs/admit` | the root bypass: dropped (§1.1, ID6); the flavor and Kerberos-level policy and the netgroup allowlist: not here, unowned in §6.1 |

### 6.1 Deferral ledger

What the plan knowingly does not build. Each row cites the section that defers it.

| Deferred | Why | Owner | Trigger |
| --- | --- | --- | --- |
| The CHALLENGE's AV pairs, `MsvAvNbComputerName` among them put in through the seam E7's T7.11 builds | O3: an RFC 22 amendment. `MsvAvNbComputerName`'s value, `identity.netbios_name`, and the seam that hands `gss` it moved to E7's T7.11 on #4625, since Samba refuses a pass-through whose response names another computer. Amended by RFC 22 §4.1, which reads the names through `ServerNames` (RFC 17 §3.1), added by RFC 22's plan's T4.2 | RFC 22 plan (#3911) | its session epic |
| `lsarpc`'s `OpenPolicy`, `LookupSids` and `OpenPolicy3` (opnums 6, 15, 130) | O3: RFC 22 §5.2 | RFC 22 plan (#3911) | its IPC$ epic |
| Dropping a tree kept across a guest or anonymous re-authentication, whose new opens on a share with `MinProof` `None` and guest access off are decided for `Anonymous` | O3: an RFC 22 change, RFC 22 §4.1's decision keeps the trees | RFC 22 plan (#3911) | its session epic |
| RFC 20 §4.5's adapter rows for `ErrLogonFailure` and `ErrUnknownPrincipal`, which `Spell` and `Find` also return | O3, E1: SMB's in RFC 22's table, NFS's in RFC 21's | RFC 22 plan (#3911); RFC 21 plan | each plan's error-mapping epic |
| `AUTH_SYS` and `AUTH_NONE` (RFC 18 §3.2) | NFS is v1.1 (header, O2) | RFC 21 plan | `post-v1`: RFC 21's plan starts |
| uid and gid mapping and the mints a claimed uid triggers (RFC 18 §4.3, §5.5); until then a `Claimed` proof answers `ErrAccess` | header, O2, §4.3's `ponytail:` | RFC 21 plan | `post-v1`: RFC 21's plan starts |
| NFSv4 owner strings (RFC 18 §4.5) and `FuzzOwnerString` | header, §1.4, O2 | RFC 21 plan | `post-v1`: RFC 21's plan starts |
| `ManageGIDs` | header, O2 | RFC 21 plan | `post-v1`: RFC 21's plan starts |
| RFC 18 §10's NFS rows and NFS halves | §1.4, O2 | RFC 21 plan | `post-v1`: RFC 21's plan starts |
| OpenID Connect's `TokenVerifier` (RFC 18 §8.2) and §10's token rows | header, §1.4, O2; RFC 23's plan (#4050) defers it too | unowned | OpenID Connect sign-in planned |
| RFC 25's `logon` stream; attempts are log lines | §4.3's `ponytail:`, O2 | RFC 25 | RFC 25 §4's sink built |
| Caches charged to RFC 24's connection-state pool, not fixed counts | §4.3's `ponytail:` | RFC 24 plan | RFC 24's plan lands |
| A machine password's rotation waiting on every node; one machine account, several nodes (RFC 18 §12 item 2) | §4.3's `ponytail:`, O6 | unowned | a second node |
| Pass-through's semaphore count and its 5 s waits as settings | §4.3's `ponytail:`, D5: a constant 10 per node, Windows' `MaxConcurrentApi` default, and fixed waits | unowned | a deployment shows sign-ins answered `ErrUnavailable` with the controller below its own limit |
| Leaving the domain's route and `dfsctl` command: `leave-domain` in RFC 23 §4.1 and §4.5, `409` `not_joined`; its runner kind is epic 7's, as the join's is (#4515) | O5: RFC 18 §3.5 defined the leave after RFC 23's plan was broken down | RFC 23 plan (#4050) | #4515 is scheduled |
| Deleting the machine password's versions at a leave (RFC 18 §3.5's leave), in a step after its first | RFC 16 §3 has no delete of a whole secret, its current version included, and RFC 13 §7's `Delete` refuses until it has one (`pkg/secrets/delete.go`); until then the versions stay sealed, used by no path while `Join` reads not joined, and a later join prunes them | RFC 16 | RFC 16 §3 gains a whole-secret delete |
| Interop against a Windows Server domain controller: online and offline join, pass-through, a Windows client's ticket | O11: CI has only Samba AD (§1.5 rule 8) | unowned | v1.0's release candidate is cut |
| "roles grant nothing" | §1.4: RFC 23 §12's row | RFC 23 plan (#4050) | its epic that runs RFC 23 §12 |
| Listing every user or group record: machines, unnamed users and unnamed groups, which `ControlPlane.Users` and `ControlPlane.Groups` leave out because they walk the name index (RFC 16 §3; RFC 18 §2.4 gives a machine no name, §5.1 leaves a directory group without one) | E2: no RFC asks for it, and no RFC 23 endpoint lists them; T2.3's `UnnamedPrincipals` conformance case pins the subset | RFC 23 plan (#4050) | an RFC 23 endpoint that lists machines, unnamed users or unnamed groups; the walk it needs is now declared (RFC 16 §3's `ControlPlane.UserRecords` and `GroupRecords`, which `remap-ids` uses under #2985) |
| The share gate's flavor and Kerberos-level policy and its netgroup allowlist, deleted by RFC 20's epic 1 (its D23), to be re-derived in `internal/vfs/admit` | §6's RFC 20 rows: no epic of this plan builds them | unowned | their owner is ruled on |
| the v1 NTLM and service-principal switches, which RFC 13's rows do not carry (RFC 20's epic 1, its §9) | NTLM through pass-through is this plan's S2; nothing on the branch reads the switches | this plan | claimed or dropped before the cutover (stage 7) |
| The prune rows of E7's T7.12 (R57: the previous version pruned, no longer listed by `Versions`, and reported revocable; none pruned after a failed rotation; the prune's audited `Write` and its failed commit) and T7.15's prune of a failed offline join's kept versions (R36) | #4059's provider's `Prune` is unbuilt; T7.12 tolerates only its stub's error (epic 7's D14) | RFC 13 plan, epic 4 (T4.5, #4652) | T4.5 lands |
| Reading the forest's domains, its `trustedDomain` objects and the global catalog, to check `identity.id_source`'s `domains` and raise `id_source_collision` for a domain the clients register but `domains` does not list (RFC 18 §4.7) | the `trustedDomain` objects alone miss the forest's other domains, which SSSD finds through the global catalog, so a check built from them would look complete when it is not; the operator's one-uid check on every client covers it meanwhile | unowned | an operator reports an unlisted trust, or the post-v1 identity work starts |
| Local user and group names compared after Unicode normalisation (NFC) (RFC 18 §4.6's `ponytail:`) | the store folds case only (E2), and the store's name check (T2.10: invalid UTF-8, control characters, edge white space, over 255 bytes) normalises nothing: a name is stored as given, so two names equal after normalisation are two names | unowned | an RFC states the rule, or two names that look alike are reported |

## 7. RFC coverage

| RFC section | Epic(s) |
| --- | --- |
| RFC 18 Start here | — (explanatory) |
| RFC 18 §1, §1.1 | — (scope) |
| RFC 18 §2.1, §2.2, §2.3 | E2 |
| RFC 18 §2.4 | E2 (API-only accounts), E5 (machine principals) |
| RFC 18 §2.5 | E2 (group records), E3 (closure, cap) |
| RFC 18 §2.6 | E1 (surface), E3 (`State`), E8 (composition) |
| RFC 18 §2.7 | E1 |
| RFC 18 §3.1 | E1 (interface), E4 |
| RFC 18 §3.2 | deferred, O2 |
| RFC 18 §3.3 | E5 (imported keytab, AES), E7 (derived keytab) |
| RFC 18 §3.4 | E5 |
| RFC 18 §3.5 | E2 (NT hashes, NTLM off), E4 (local), E6 (`identity.netbios_name` against the directory's NetBIOS domain), E7 (pass-through, machine account) |
| RFC 18 §3.6 | E4 |
| RFC 18 §3.7 | E3 (resolution), E4, E5, E7 (sign-in) |
| RFC 18 §3.8 | E4, E5 (`Expires`; the refusal is the adapter's, A21) |
| RFC 18 §4.1 | E1 (interface), E2 |
| RFC 18 §4.2 | E5 (steps 1, 2, 4), E6 (step 3) |
| RFC 18 §4.3 | deferred, O2 |
| RFC 18 §4.4 | E2, E6 (a directory-domain SID) |
| RFC 18 §4.5 | deferred, O2 |
| RFC 18 §4.6 | E2 |
| RFC 18 §5.1, §5.2, §5.3, §5.4 | E6 |
| RFC 18 §5.5 | E6 (the SMB rows); the claimed-uid mint deferred, O2 |
| RFC 18 §6.1 to §6.5 | E3 |
| RFC 18 §7.1, §7.2 | E3 |
| RFC 18 §7.3 | E3, E4, E5, E6 (each its tables) |
| RFC 18 §8, §8.1 | E2 |
| RFC 18 §8.2 | deferred, O2 |
| RFC 18 §9.1 | per epic's **Done when:** |
| RFC 18 §9.2 | each epic's series (rule 3), E8 (registered) |
| RFC 18 §10 | per epic's **Done when:**; E9 (Tier 2); NFS and token rows O2 |
| RFC 18 §11 | superseded, A1 |
| RFC 18 §12 | item 1: E2 ("name case"); item 2: O6 |
| RFC 18 Appendix A | — (non-normative) |
| RFC 18 Appendix B | rule 7 (fail-open fixes) |
| RFC 16 §2.3 (`User`, root's fixed ID, `Machine`), §3 (`Minter`), `IDS‖kind` | E2 |
| RFC 16 `SEC‖id‖version`, RFC 13 §7 (a keytab's retention) | E2, E5, E7 (each prunes its rotation's previous version through #4059's `Prune`: E2 an NT hash's at the password set that replaced it, E5 a keytab's and E7 a machine password's once RFC 18 §3.3's retention passes); the password hash and the signing key are RFC 23's plan's epic 5's |
| RFC 25 §3.9 (`machine_account_unhealthy`, `machine_password_rotation_failed`) | E7, E8 (alert rules) |
| RFC 17 §4.9 (caller cache) | E3 |
| RFC 17 §4.3 (`ErrLogonFailure`, `ErrUnknownPrincipal`) | E1 |
| RFC 13 Appendix B (`identity.*`) | E2, E6, E7 (each declares what it reads through #4059's `pkg/settings`), E8 (the node's table); A2, A3 |
