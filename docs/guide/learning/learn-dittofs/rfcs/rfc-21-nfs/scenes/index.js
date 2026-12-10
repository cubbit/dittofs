// The animated scenes of the RFC 21 deck. Labels are deck string keys, or
// literals after '=' (wire names, node names and statuses stay in English).

const S = 'scenes';

// Where NFS state lives: what EXCHANGE_ID, CREATE_SESSION, the walk to the
// share and an OPEN leave on the gateway node and at the primary ('Start
// here' step 1, §3.2, §5.1, §5.2, §7.1).
const placement = {
  viewBox: [1200, 330],
  nodes: [
    { id: 'build01', x: 20, y: 120, w: 220, h: 86, kind: 'client', label: '=build01', sub: `${S}.placement.client` },
    { id: 'p1', x: 460, y: 120, w: 240, h: 86, kind: 'adapter', label: '=P1', sub: `${S}.common.gateway` },
    { id: 's1', x: 900, y: 120, w: 280, h: 86, kind: 'service', label: '=S1', sub: `${S}.common.primary` },
  ],
  links: [
    { id: 'l1', from: 'build01', to: 'p1' },
    { id: 'l2', from: 'p1', to: 's1' },
  ],
  steps: [
    {
      focus: ['build01', 'p1'],
      packets: [{ link: 'l1', label: '=EXCHANGE_ID' }, { link: 'l1', reverse: true, tone: 'good' }],
      marks: [{ on: 'build01', text: `${S}.placement.clientId`, tone: 'info', below: true }],
    },
    {
      focus: ['build01', 'p1'],
      clear: true,
      packets: [{ link: 'l1', label: '=CREATE_SESSION' }, { link: 'l1', reverse: true, tone: 'good' }],
      marks: [
        { on: 'p1', text: `${S}.placement.session`, tone: 'info' },
        { on: 'build01', text: `${S}.placement.confirmed`, tone: 'good', below: true },
      ],
    },
    {
      focus: ['build01', 'p1'],
      packets: [{ link: 'l1', label: '=LOOKUP' }, { link: 'l1', reverse: true, tone: 'good' }],
      marks: [{ on: 'build01', text: `${S}.placement.handle`, tone: 'info' }],
    },
    {
      focus: ['p1', 's1'],
      packets: [
        { link: 'l1', label: '=OPEN' }, { link: 'l2' },
        { link: 'l2', reverse: true, tone: 'good' }, { link: 'l1', reverse: true, tone: 'good', label: '=stateid' },
      ],
      marks: [{ on: 's1', text: `${S}.placement.open`, tone: 'good', below: true }],
    },
  ],
};

// A lock request from another client recalls a delegation before the lock is
// decided, and is told to retry meanwhile (§5.3, §3.4, invariant N14).
const recall = {
  viewBox: [1200, 330],
  nodes: [
    { id: 'build01', x: 20, y: 30, w: 240, h: 84, kind: 'client', label: '=build01', sub: `${S}.recall.holder` },
    { id: 'ci02', x: 20, y: 222, w: 240, h: 84, kind: 'client', label: '=ci02', sub: `${S}.recall.other` },
    { id: 'p1', x: 420, y: 30, w: 200, h: 84, kind: 'adapter', label: '=P1' },
    { id: 'p2', x: 420, y: 222, w: 200, h: 84, kind: 'adapter', label: '=P2' },
    { id: 's1', x: 870, y: 126, w: 300, h: 84, kind: 'service', label: '=S1', sub: `${S}.common.primary` },
  ],
  links: [
    { id: 'lb', from: 'build01', to: 'p1' },
    { id: 'lp1', from: 'p1', to: 's1' },
    { id: 'lc', from: 'ci02', to: 'p2' },
    { id: 'lp2', from: 'p2', to: 's1' },
  ],
  steps: [
    {
      focus: ['build01', 's1'],
      marks: [{ on: 's1', text: `${S}.recall.granted`, tone: 'info' }],
    },
    {
      focus: ['ci02', 'p2', 's1'],
      packets: [
        { link: 'lc', label: '=LOCK' }, { link: 'lp2' },
        { link: 'lp2', reverse: true, tone: 'warn' },
        { link: 'lc', reverse: true, tone: 'warn', label: '=NFS4ERR_DELAY' },
      ],
      marks: [{ on: 'ci02', text: `${S}.recall.retry`, tone: 'warn', dx: 90 }],
    },
    {
      focus: ['s1', 'p1', 'build01'],
      packets: [{ link: 'lp1', reverse: true, tone: 'warn', label: '=CB_RECALL' }, { link: 'lb', reverse: true, tone: 'warn' }],
      marks: [{ on: 'p1', text: `${S}.recall.backChannel`, tone: 'info', below: true }],
    },
    {
      focus: ['build01', 's1'],
      clear: true,
      packets: [{ link: 'lb', label: '=DELEGRETURN' }, { link: 'lp1' }],
      marks: [{ on: 's1', text: `${S}.recall.returned`, tone: 'good' }],
    },
    {
      focus: ['ci02', 's1'],
      packets: [
        { link: 'lc', label: '=LOCK' }, { link: 'lp2' },
        { link: 'lp2', reverse: true, tone: 'good' }, { link: 'lc', reverse: true, tone: 'good' },
      ],
      marks: [{ on: 'ci02', text: `${S}.recall.decided`, tone: 'good', dx: 90 }],
    },
  ],
};

// build01's day: a lost gateway node, then a lost primary ('Start here' steps
// 3–4, §3.2, §5.4).
const failover = {
  viewBox: [1200, 400],
  nodes: [
    { id: 'build01', x: 20, y: 160, w: 210, h: 84, kind: 'client', label: '=build01' },
    { id: 'p1', x: 380, y: 50, w: 210, h: 84, kind: 'adapter', label: '=P1', sub: `${S}.common.gateway` },
    { id: 'p2', x: 380, y: 270, w: 210, h: 84, kind: 'adapter', label: '=P2', sub: `${S}.common.gateway` },
    { id: 's1', x: 820, y: 50, w: 250, h: 84, kind: 'service', label: '=S1', sub: `${S}.common.primary` },
    { id: 's2', x: 820, y: 270, w: 250, h: 84, kind: 'service', label: `${S}.failover.newPrimary`, hidden: true },
  ],
  links: [
    { id: 'a1', from: 'build01', to: 'p1' },
    { id: 'a2', from: 'build01', to: 'p2', hidden: true },
    { id: 'p1s1', from: 'p1', to: 's1' },
    { id: 'p2s1', from: 'p2', to: 's1', hidden: true },
    { id: 'p2s2', from: 'p2', to: 's2', hidden: true },
  ],
  steps: [
    {
      focus: ['build01', 'p1', 's1'],
      packets: [{ link: 'a1', label: '=WRITE' }, { link: 'p1s1' }, { link: 'p1s1', reverse: true, tone: 'good' }],
      tone: { p1: 'bad' },
      marks: [{ on: 'p1', text: `${S}.failover.lost`, tone: 'bad' }],
    },
    {
      focus: ['build01', 'p2'],
      clear: true,
      dim: ['a1', 'p1s1'],
      show: ['a2'],
      packets: [{ link: 'a2', label: '=SEQUENCE' }, { link: 'a2', reverse: true, tone: 'bad', label: '=NFS4ERR_BADSESSION' }],
      marks: [{ on: 'p2', text: `${S}.failover.unknown`, tone: 'warn', below: true }],
    },
    {
      focus: ['build01', 'p2', 's1'],
      clear: true,
      show: ['p2s1'],
      packets: [
        { link: 'a2', label: '=CREATE_SESSION' }, { link: 'a2', reverse: true, tone: 'good' },
        { link: 'a2', label: '=WRITE' }, { link: 'p2s1' },
        { link: 'p2s1', reverse: true, tone: 'good' }, { link: 'a2', reverse: true, tone: 'good' },
      ],
      marks: [{ on: 's1', text: `${S}.failover.untouched`, tone: 'good' }],
    },
    {
      focus: ['s2'],
      clear: true,
      tone: { s1: 'bad' },
      dim: ['p2s1'],
      show: ['s2', 'p2s2'],
      marks: [{ on: 's2', text: `${S}.failover.grace`, tone: 'warn', below: true }],
    },
    {
      focus: ['build01', 'p2', 's2'],
      packets: [
        { link: 'a2', label: '=OPEN CLAIM_PREVIOUS' }, { link: 'p2s2' },
        { link: 'p2s2', reverse: true, tone: 'good' }, { link: 'a2', reverse: true, tone: 'good' },
        { link: 'a2', label: '=LOCK reclaim' }, { link: 'p2s2' },
        { link: 'p2s2', reverse: true, tone: 'good' }, { link: 'a2', reverse: true, tone: 'good' },
        { link: 'a2', label: '=RECLAIM_COMPLETE' }, { link: 'p2s2' },
        { link: 'p2s2', reverse: true, tone: 'good' }, { link: 'a2', reverse: true, tone: 'good' },
      ],
      marks: [{ on: 'build01', text: `${S}.failover.reclaimed`, tone: 'good', below: true }],
    },
  ],
};

export default { placement, recall, failover };
