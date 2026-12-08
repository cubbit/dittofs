// The animated scenes of the RFC 4 deck. Labels are deck string keys, or
// literals after '=' (block names, error names and sizes stay as they are).

const S = 'scenes';
const box = (id, kind, label, sub, x, y, extra = {}) => ({ id, kind, label, sub, x, y, w: 200, h: 84, ...extra });

// The RFC's own example: block K1 of alice's disk, one bit flipped on the way,
// the put refused, the syncer's retry stored.
const put = {
  viewBox: [1200, 300],
  nodes: [
    box('journal', 'store', `${S}.cast.journal`, `${S}.cast.nvme`, 10, 100),
    box('codec', 'service', `${S}.cast.codec`, `${S}.cast.encodes`, 250, 100),
    box('syncer', 'service', `${S}.cast.syncer`, `${S}.cast.retries`, 490, 100),
    box('store', 'adapter', `${S}.cast.store`, `${S}.cast.oneTry`, 730, 100),
    box('bucket', 'store', '=dfs-data', `${S}.cast.bucket`, 970, 100),
  ],
  links: [
    { id: 'j-c', from: 'journal', to: 'codec' },
    { id: 'c-s', from: 'codec', to: 'syncer' },
    { id: 's-t', from: 'syncer', to: 'store' },
    { id: 't-b', from: 'store', to: 'bucket' },
  ],
  steps: [
    {
      focus: ['journal', 'codec'],
      packets: [{ link: 'j-c' }, { link: 'c-s', label: '=K1' }],
    },
    {
      focus: ['syncer', 'store'],
      packets: [{ link: 's-t', label: '=K1' }],
      marks: [{ on: 'store', text: `${S}.put.checksum`, tone: 'info', below: true }],
    },
    {
      focus: ['store', 'bucket'],
      packets: [{ link: 't-b', label: '=4 MiB', tone: 'bad' }],
      tone: { bucket: 'bad' },
      marks: [{ on: 'bucket', text: `${S}.put.refused`, tone: 'bad', below: true }],
    },
    {
      focus: ['store', 'syncer'],
      packets: [{ link: 's-t', reverse: true, tone: 'bad', label: '=ErrCorrupt' }],
      marks: [{ on: 'syncer', text: `${S}.put.noRetry`, tone: 'info', below: true }],
    },
    {
      focus: ['journal', 'codec', 'syncer', 'store', 'bucket'],
      clear: true,
      tone: { bucket: 'good' },
      packets: [{ link: 'j-c' }, { link: 'c-s' }, { link: 's-t', label: '=K1' }, { link: 't-b', label: '=4 MiB' }],
      marks: [{ on: 'syncer', text: `${S}.put.sameBytes`, tone: 'info', below: true }],
    },
    {
      focus: ['store', 'syncer', 'journal'],
      tone: { journal: 'good' },
      packets: [{ link: 't-b', reverse: true, tone: 'good', label: '=nil' }, { link: 's-t', reverse: true, tone: 'good' }],
      marks: [
        { on: 'bucket', text: `${S}.put.stored`, tone: 'good', below: true },
        { on: 'journal', text: `${S}.put.release`, tone: 'good', below: true },
      ],
    },
  ],
};

// A ranged read of one chunk: exact bytes, decoded and verified; then a range
// the service clamps, reported as damage rather than as short data.
const read = {
  viewBox: [1200, 300],
  nodes: [
    box('engine', 'service', `${S}.cast.engine`, `${S}.cast.needs`, 10, 100),
    box('codec', 'service', `${S}.cast.codec`, `${S}.cast.encodes`, 330, 100),
    box('store', 'adapter', `${S}.cast.store`, `${S}.cast.oneTry`, 650, 100),
    box('bucket', 'store', '=dfs-data', `${S}.cast.bucket`, 970, 100),
  ],
  links: [
    { id: 'e-c', from: 'engine', to: 'codec' },
    { id: 'c-s', from: 'codec', to: 'store' },
    { id: 's-b', from: 'store', to: 'bucket' },
  ],
  steps: [
    {
      focus: ['engine', 'codec', 'store', 'bucket'],
      packets: [{ link: 'e-c', label: '=K1' }, { link: 'c-s' }, { link: 's-b', label: `${S}.read.range` }],
    },
    {
      focus: ['bucket', 'store', 'codec'],
      packets: [{ link: 's-b', reverse: true, label: '=256 KiB' }, { link: 'c-s', reverse: true }],
      marks: [{ on: 'store', text: `${S}.read.exact`, tone: 'good', below: true }],
    },
    {
      focus: ['codec', 'engine'],
      tone: { engine: 'good' },
      packets: [{ link: 'e-c', reverse: true, tone: 'good' }],
      marks: [{ on: 'codec', text: `${S}.read.verified`, tone: 'good', below: true }],
    },
    {
      focus: ['bucket', 'store'],
      clear: true,
      tone: { engine: null },
      packets: [{ link: 's-b', reverse: true, tone: 'bad', label: `${S}.read.fewer` }],
      marks: [{ on: 'store', text: '=ErrInvalid', tone: 'bad', below: true }],
    },
    {
      focus: ['store', 'codec', 'engine'],
      tone: { engine: 'bad' },
      packets: [{ link: 'c-s', reverse: true, tone: 'bad' }, { link: 'e-c', reverse: true, tone: 'bad', label: '=ErrMalformed' }],
      marks: [{ on: 'codec', text: `${S}.read.malformed`, tone: 'bad', below: true }],
    },
  ],
};

export default { put, read };
