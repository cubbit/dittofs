// The animated scenes of the RFC 5 deck. Labels are deck string keys, or
// literals after '=' (algorithm names, sizes and error names stay as they are).

const S = 'scenes';
const box = (id, kind, label, sub, x, y, extra = {}) => ({ id, kind, label, sub, x, y, w: 200, h: 84, ...extra });

// The RFC's own example: chunk X of alice's profile disk, written in February
// under compress-then-encrypt, compression turned off in March, read back in
// April by following X's envelope rather than the configuration.
const life = {
  viewBox: [1200, 380],
  nodes: [
    box('chunk', 'client', `${S}.cast.chunk`, `${S}.cast.plain`, 10, 40),
    box('compress', 'service', `${S}.cast.compress`, '=zstd', 330, 40),
    box('encrypt', 'service', `${S}.cast.encrypt`, '=AES-256-GCM', 650, 40),
    box('bucket', 'store', '=dfs-data', `${S}.cast.body`, 970, 40),
    box('hash', 'store', `${S}.cast.chunkId`, `${S}.cast.localMeta`, 10, 240),
    box('alice', 'client', `${S}.cast.alice`, `${S}.cast.april`, 970, 240),
  ],
  links: [
    { id: 'c-h', from: 'chunk', to: 'hash' },
    { id: 'c-z', from: 'chunk', to: 'compress' },
    { id: 'z-e', from: 'compress', to: 'encrypt' },
    { id: 'e-b', from: 'encrypt', to: 'bucket' },
    { id: 'c-a', from: 'chunk', to: 'alice', via: [[330, 190], [1070, 190]] },
  ],
  steps: [
    {
      focus: ['chunk', 'hash'],
      packets: [{ link: 'c-h', label: '=X' }],
      marks: [{ on: 'hash', text: `${S}.life.hashedFirst`, tone: 'info', below: true }],
    },
    {
      focus: ['chunk', 'compress'],
      packets: [{ link: 'c-z', label: '=256 KiB' }],
      marks: [{ on: 'compress', text: '=256 → 150 KiB', tone: 'good', below: true }],
    },
    {
      focus: ['compress', 'encrypt', 'bucket'],
      packets: [{ link: 'z-e', label: '=150 KiB' }, { link: 'e-b', label: '=X' }],
      tone: { bucket: 'good' },
      marks: [{ on: 'bucket', text: `${S}.life.envelope`, tone: 'good', below: true }],
    },
    {
      focus: ['compress'],
      clear: true,
      marks: [
        { on: 'compress', text: `${S}.life.off`, tone: 'bad', below: true },
        { on: 'bucket', text: `${S}.life.untouched`, tone: 'info', below: true },
      ],
    },
    {
      focus: ['bucket', 'encrypt', 'compress', 'chunk'],
      packets: [
        { link: 'e-b', reverse: true, label: '=X' },
        { link: 'z-e', reverse: true },
        { link: 'c-z', reverse: true },
      ],
      marks: [{ on: 'encrypt', text: `${S}.life.followed`, tone: 'good', below: true }],
    },
    {
      focus: ['hash', 'chunk', 'alice'],
      tone: { alice: 'good' },
      packets: [{ link: 'c-h', reverse: true, label: `${S}.life.idLabel` }, { link: 'c-a', tone: 'good', label: '=256 KiB' }],
      marks: [{ on: 'chunk', text: `${S}.life.matches`, tone: 'good' }],
    },
  ],
};

// Someone who can write the bucket tampers with a body of alice's: each
// attempt ends as a corrupt-chunk error, and a planted key ID never reaches
// the material provider.
const tamper = {
  viewBox: [1200, 380],
  nodes: [
    box('writer', 'client', `${S}.cast.writer`, `${S}.cast.canWrite`, 10, 40),
    box('bucket', 'store', '=dfs-data', `${S}.cast.body`, 330, 40),
    box('codec', 'service', `${S}.cast.codec`, `${S}.cast.readsEnvelope`, 650, 40),
    box('engine', 'service', `${S}.cast.engine`, `${S}.cast.wantsChunk`, 970, 40),
    box('meta', 'store', `${S}.cast.blockMeta`, `${S}.cast.censusIds`, 650, 240),
    box('provider', 'store', `${S}.cast.provider`, `${S}.cast.holdsKeys`, 970, 240),
  ],
  links: [
    { id: 'w-b', from: 'writer', to: 'bucket' },
    { id: 'b-c', from: 'bucket', to: 'codec' },
    { id: 'c-e', from: 'codec', to: 'engine' },
    { id: 'c-m', from: 'codec', to: 'meta' },
    { id: 'c-p', from: 'codec', to: 'provider', dashed: true },
  ],
  steps: [
    {
      focus: ['writer', 'bucket'],
      packets: [{ link: 'w-b', tone: 'bad', label: `${S}.tamper.noEncrypt` }],
      tone: { bucket: 'bad' },
    },
    {
      focus: ['bucket', 'codec', 'engine'],
      packets: [{ link: 'b-c' }, { link: 'c-e', tone: 'bad', label: '=ErrCorrupt' }],
      marks: [{ on: 'codec', text: `${S}.tamper.required`, tone: 'bad', below: true }],
    },
    {
      focus: ['writer', 'bucket', 'codec'],
      clear: true,
      packets: [{ link: 'w-b', tone: 'bad', label: `${S}.tamper.twoCompress` }, { link: 'b-c' }],
      marks: [{ on: 'codec', text: `${S}.tamper.beforeDecode`, tone: 'bad', below: true }],
    },
    {
      focus: ['writer', 'bucket', 'codec', 'meta'],
      clear: true,
      dim: ['provider'],
      packets: [
        { link: 'w-b', tone: 'bad', label: `${S}.tamper.plantedKey` },
        { link: 'b-c' },
        { link: 'c-m', bounce: true },
      ],
      marks: [
        { on: 'meta', text: `${S}.tamper.notListed`, tone: 'bad', below: true },
        { on: 'provider', text: `${S}.tamper.neverAsked`, tone: 'info', below: true },
      ],
    },
    {
      focus: ['codec', 'meta', 'engine'],
      clear: true,
      undim: ['provider'],
      packets: [{ link: 'c-m', reverse: true, label: `${S}.life.idLabel` }, { link: 'c-e', tone: 'bad', label: '=ErrCorrupt' }],
      marks: [{ on: 'codec', text: `${S}.tamper.mustMatch`, tone: 'info', below: true }],
    },
  ],
};

export default { life, tamper };
