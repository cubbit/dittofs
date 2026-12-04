// The animated scenes of the RFC 3 deck. Labels are deck string keys, or
// literals after '=' (block names, counts and the bucket's name stay as they are).

const S = 'scenes';
const box = (id, kind, label, sub, x, y, extra = {}) => ({ id, kind, label, sub, x, y, w: 210, h: 84, ...extra });

// The RFC's own example: a pre-warm of builds/ and alice's cold read, with one
// first-come queue and then with classes.
const queue = {
  viewBox: [1200, 300],
  nodes: [
    box('prewarm', 'client', `${S}.cast.prewarm`, '=builds', 10, 20),
    box('alice', 'client', '=alice-pc', '=profiles', 10, 180),
    box('engine', 'service', `${S}.cast.engine`, `${S}.cast.decides`, 330, 100),
    box('fetcher', 'service', `${S}.cast.fetcher`, `${S}.cast.workers128`, 650, 100),
    box('bucket', 'store', '=dfs-data', `${S}.cast.bucket`, 970, 100),
  ],
  links: [
    { id: 'p-e', from: 'prewarm', to: 'engine' },
    { id: 'a-e', from: 'alice', to: 'engine' },
    { id: 'e-f', from: 'engine', to: 'fetcher' },
    { id: 'f-b', from: 'fetcher', to: 'bucket' },
  ],
  steps: [
    {
      focus: ['prewarm', 'engine', 'fetcher'],
      packets: [{ link: 'p-e' }, { link: 'e-f', label: '=12,800' }],
      marks: [{ on: 'fetcher', text: `${S}.queue.guesses`, tone: 'info', below: true }],
    },
    {
      focus: ['alice', 'fetcher'],
      packets: [{ link: 'a-e' }, { link: 'e-f', label: '=1' }],
      tone: { alice: 'bad' },
      marks: [{ on: 'alice', text: '=~20 s', tone: 'bad', below: true }],
    },
    {
      focus: ['alice', 'fetcher'],
      tone: { alice: 'good' },
      clear: true,
      marks: [
        { on: 'fetcher', text: `${S}.queue.demandFirst`, tone: 'good', below: true },
        { on: 'alice', text: '=~200 ms', tone: 'good', below: true },
      ],
    },
    {
      focus: ['fetcher', 'bucket', 'engine', 'alice'],
      packets: [
        { link: 'f-b', label: '=256 KiB', bounce: true },
        { link: 'e-f', reverse: true, tone: 'good' },
        { link: 'a-e', reverse: true, tone: 'good' },
      ],
      marks: [{ on: 'engine', text: `${S}.queue.verified`, tone: 'good', below: true }],
    },
  ],
};

// A block of alice's disk goes out while she keeps writing to it.
const reference = {
  viewBox: [1200, 320],
  nodes: [
    box('alice', 'client', '=alice-pc', '=profiles', 10, 10),
    box('journal', 'store', `${S}.cast.journal`, `${S}.cast.offered`, 10, 200),
    box('plan', 'service', '=K7', `${S}.cast.plan`, 330, 200, { hidden: true }),
    box('worker', 'service', `${S}.cast.worker`, `${S}.cast.uploader`, 650, 200),
    box('bucket', 'store', '=dfs-data', `${S}.cast.bucket`, 970, 200),
  ],
  links: [
    { id: 'a-j', from: 'alice', to: 'journal' },
    { id: 'j-w', from: 'journal', to: 'worker', via: [[220, 175], [755, 175]], dashed: true },
    { id: 'p-w', from: 'plan', to: 'worker' },
    { id: 'w-b', from: 'worker', to: 'bucket' },
  ],
  steps: [
    { focus: ['plan'], show: ['plan'] },
    { focus: ['plan'], marks: [{ on: 'plan', text: `${S}.reference.noCopy`, tone: 'info', below: true }] },
    {
      focus: ['alice', 'journal'],
      packets: [{ link: 'a-j', label: `${S}.reference.newWrite` }],
      marks: [{ on: 'journal', text: `${S}.reference.kept`, tone: 'good', below: true }],
    },
    {
      focus: ['journal', 'worker', 'bucket'],
      clear: true,
      packets: [{ link: 'j-w' }, { link: 'w-b', label: '=K7' }],
      marks: [{ on: 'worker', text: `${S}.reference.rehash`, tone: 'info', below: true }],
    },
    {
      focus: ['bucket'],
      tone: { bucket: 'good' },
      packets: [{ link: 'w-b', reverse: true, tone: 'good' }],
      marks: [{ on: 'bucket', text: `${S}.reference.acked`, tone: 'good', below: true }],
    },
  ],
};

// Twenty readers of one cold chunk share one fetch.
const join = {
  viewBox: [1200, 320],
  nodes: [
    box('first', 'client', `${S}.cast.firstReader`, '=builds', 10, 20),
    box('others', 'client', `${S}.cast.others`, '=builds', 10, 200, { hidden: true }),
    box('fetch', 'service', `${S}.cast.oneFetch`, `${S}.cast.oneWorker`, 490, 110),
    box('bucket', 'store', '=dfs-data', `${S}.cast.bucket`, 970, 110),
  ],
  links: [
    { id: 'f1', from: 'first', to: 'fetch' },
    { id: 'o1', from: 'others', to: 'fetch' },
    { id: 'f-b', from: 'fetch', to: 'bucket' },
  ],
  steps: [
    { focus: ['first', 'fetch', 'bucket'], packets: [{ link: 'f1' }, { link: 'f-b', label: '=get' }] },
    {
      focus: ['others', 'fetch'],
      show: ['others'],
      packets: [{ link: 'o1', label: '=19' }],
      marks: [{ on: 'fetch', text: `${S}.join.noWorker`, tone: 'info', below: true }],
    },
    {
      focus: ['first', 'fetch'],
      dim: ['first'],
      clear: true,
      marks: [{ on: 'fetch', text: `${S}.join.goesOn`, tone: 'good', below: true }],
    },
    {
      focus: ['others'],
      marks: [{ on: 'others', text: `${S}.join.detached`, tone: 'warn', below: true }],
    },
    {
      focus: ['fetch', 'others', 'bucket'],
      clear: true,
      packets: [{ link: 'f-b', reverse: true, tone: 'good' }, { link: 'o1', reverse: true, tone: 'good' }],
      marks: [{ on: 'bucket', text: `${S}.join.oneGet`, tone: 'good', below: true }],
    },
  ],
};

// A put whose reply is lost.
const unknown = {
  viewBox: [1200, 320],
  nodes: [
    box('engine', 'service', `${S}.cast.engine`, `${S}.cast.mints`, 10, 110),
    box('uploader', 'service', `${S}.cast.uploader`, `${S}.cast.syncer`, 490, 110),
    box('bucket', 'store', '=dfs-data', `${S}.cast.bucket`, 970, 110),
    box('gc', 'service', '=GC', `${S}.cast.orphans`, 970, 10, { h: 64, hidden: true }),
  ],
  links: [
    { id: 'e-u', from: 'engine', to: 'uploader' },
    { id: 'u-b', from: 'uploader', to: 'bucket' },
    { id: 'g-b', from: 'gc', to: 'bucket', dashed: true },
  ],
  steps: [
    {
      focus: ['engine', 'uploader'],
      packets: [{ link: 'e-u', label: '=K9' }],
      marks: [{ on: 'engine', text: `${S}.unknown.intent`, tone: 'info', below: true }],
    },
    {
      focus: ['uploader', 'bucket'],
      packets: [{ link: 'u-b', label: '=K9' }],
      marks: [{ on: 'bucket', text: `${S}.unknown.stored`, tone: 'warn', below: true }],
    },
    {
      focus: ['uploader'],
      tone: { uploader: 'bad' },
      marks: [{ on: 'uploader', text: `${S}.unknown.notStored`, tone: 'bad', below: true }],
    },
    {
      focus: ['uploader', 'bucket'],
      tone: { uploader: null },
      clear: true,
      packets: [{ link: 'u-b', label: '=K9', tone: 'good' }],
      marks: [{ on: 'bucket', text: `${S}.unknown.oneObject`, tone: 'good', below: true }],
    },
    {
      focus: ['engine', 'gc'],
      show: ['gc'],
      clear: true,
      packets: [{ link: 'g-b' }],
      marks: [
        { on: 'engine', text: `${S}.unknown.newName`, tone: 'info', below: true },
        { on: 'bucket', text: `${S}.unknown.orphan`, tone: 'warn', below: true },
      ],
    },
  ],
};

// dfs-data goes dark for two minutes.
const outage = {
  viewBox: [1200, 330],
  nodes: [
    box('readers', 'client', `${S}.cast.reads`, '=builds', 10, 10),
    box('writers', 'client', `${S}.cast.writes`, '=profiles', 10, 220),
    box('fetcher', 'service', `${S}.cast.fetcher`, `${S}.cast.getDir`, 490, 10),
    box('journal', 'store', `${S}.cast.journal`, '=N1', 330, 220),
    box('uploader', 'service', `${S}.cast.uploader`, `${S}.cast.putDir`, 650, 220),
    box('bucket', 'store', '=dfs-data', `${S}.cast.bucket`, 970, 115),
  ],
  links: [
    { id: 'r-f', from: 'readers', to: 'fetcher' },
    { id: 'f-b', from: 'fetcher', to: 'bucket' },
    { id: 'w-j', from: 'writers', to: 'journal' },
    { id: 'j-u', from: 'journal', to: 'uploader' },
    { id: 'u-b', from: 'uploader', to: 'bucket' },
  ],
  steps: [
    {
      focus: ['fetcher', 'bucket'],
      tone: { bucket: 'bad' },
      packets: [{ link: 'f-b', label: '=probe', bounce: true, tone: 'bad' }],
      marks: [{ on: 'bucket', text: '=✗ ✗', tone: 'bad', below: true }],
    },
    {
      focus: ['readers', 'fetcher'],
      packets: [{ link: 'r-f', bounce: true, tone: 'bad' }],
      marks: [{ on: 'fetcher', text: `${S}.outage.refused`, tone: 'bad', below: true }],
    },
    {
      focus: ['writers', 'journal'],
      packets: [{ link: 'w-j', tone: 'good' }],
      marks: [{ on: 'journal', text: `${S}.outage.untilFull`, tone: 'warn', below: true }],
    },
    {
      focus: ['bucket'],
      marks: [{ on: 'bucket', text: `${S}.outage.oneLine`, tone: 'info', dy: -2 }],
    },
    {
      focus: ['fetcher', 'uploader', 'bucket'],
      tone: { bucket: 'good' },
      clear: true,
      packets: [{ link: 'f-b', label: '=probe', bounce: true, tone: 'good' }, { link: 'u-b', label: '=probe', bounce: true, tone: 'good', with: true }],
      marks: [{ on: 'bucket', text: '=✓ ✓', tone: 'good', below: true }],
    },
  ],
};

export default { queue, reference, join, unknown, outage };
