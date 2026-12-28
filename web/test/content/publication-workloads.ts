const MIB = 1024 * 1024
const mixed = [100, 2000, 40000, 150, 1000, 8000, 200, 8192, 150000, MIB / 2, 1024, 2048]

// Browser commits can expose a bulk frontier before either path returns its
// next fragment. Include framing in the relay budget, even on a winning race.
export const publicationWorkloads = [
  // A delayed early block can leave the output cursor far behind the network.
  // The initial relay block is useful, but a second would extend the transfer.
  ...[12 * MIB, 12 * MIB + 1].map(bytes => ({
    name: `spare relay read-ahead cannot delay a measured direct finish (${bytes} bytes)`,
    fileBytes: [bytes], repeat: 1, commitMs: 8,
    paths: [
      { route: 'direct', rttMs: 180, kiBps: 8192 },
      { route: 'application-relay', rttMs: 220, kiBps: 1170 },
    ],
    maxMs: 1950, maxRelayBytes: MIB + 4096, maxRedundantBytes: 0,
  })),
  {
    name: 'a first relay fragment cannot delay measured direct read-ahead',
    fileBytes: [3 * MIB], repeat: 1, commitMs: 8,
    paths: [
      { route: 'direct', rttMs: 60, kiBps: 3072 },
      { route: 'application-relay', rttMs: 40, kiBps: 1536 },
    ],
    maxMs: 825, maxRelayBytes: MIB + 4096, maxRedundantBytes: 0,
  },
  {
    name: 'a staggered reply grants credit without throttling the next direct stream',
    fileBytes: [...mixed, MIB / 4],
    repeat: 1, commitMs: 8,
    paths: [
      { route: 'direct', rttMs: 60, kiBps: 3072 },
      { route: 'application-relay', rttMs: 40, kiBps: 256 },
    ],
    maxMs: 750, maxRelayBytes: 65536, maxRedundantBytes: 0,
  },
  ...[2 * MIB, 2 * MIB + 1].map(bytes => ({
    name: `a short read-ahead cannot borrow speculative rate headroom (${bytes} bytes)`,
    fileBytes: [...mixed, bytes],
    repeat: 1, commitMs: 8,
    paths: [
      { route: 'direct', rttMs: 20, kiBps: 1536 },
      { route: 'application-relay', rttMs: 40, kiBps: 512 },
    ],
    maxMs: 2050, maxRelayBytes: 16384, maxRedundantBytes: 0,
  })),
  {
    name: 'one clock tick between tiny replies cannot rule out fast relay delivery',
    fileBytes: [...mixed, 2 * MIB], repeat: 1, commitMs: 8,
    paths: [
      { route: 'direct', rttMs: 10, kiBps: 1536 },
      { route: 'application-relay', rttMs: 40, kiBps: 8192 },
    ],
    maxMs: 600, maxRelayBytes: 2 * MIB + MIB / 2 + 65536, maxRedundantBytes: 0,
  },
  {
    name: 'a narrow relay cannot strand the middle block of a short range',
    fileBytes: [...mixed, 3 * MIB], repeat: 1, commitMs: 8,
    paths: [
      { route: 'direct', rttMs: 20, kiBps: 512 },
      { route: 'application-relay', rttMs: 40, kiBps: 128 },
    ],
    maxMs: 7600, maxRelayBytes: 32768, maxRedundantBytes: 0,
  },
  ...[
    { kiBps: 12288, maxMs: 650, maxRelayBytes: 2 * MIB + 4096 },
    { kiBps: 512, maxMs: 2600, maxRelayBytes: MIB + 4096 },
  ].map(({ kiBps, maxMs, maxRelayBytes }) => ({
    name: `a pending bulk reply competes with a measured direct stream (${kiBps} KiB/s)`,
    fileBytes: [128000, 1024, 8192, 8192, 2 * MIB], repeat: 1, commitMs: 8,
    paths: [
      { route: 'direct', rttMs: 10, kiBps: 512 },
      { route: 'application-relay', rttMs: 150, kiBps },
    ],
    maxMs, maxRelayBytes, maxRedundantBytes: 0,
  })),
  {
    name: 'a lone slow reply cannot outrank a short direct stream at startup',
    fileBytes: [4096, 8192, 4096, 1024, 1024, 4096, 128000, MIB], repeat: 1, commitMs: 71,
    paths: [
      { route: 'direct', rttMs: 20, kiBps: 512 },
      { route: 'application-relay', rttMs: 40, kiBps: 128 },
    ],
    maxMs: 2600, maxRelayBytes: 16384, maxRedundantBytes: 0,
  },
  {
    name: 'a pending direct stream keeps the final block off a slower relay',
    fileBytes: [1024, 2048, 3072, 1024, 2048, 128000, 1024, 2048, 1048576],
    repeat: 1, commitMs: 71,
    paths: [
      { route: 'direct', rttMs: 20, kiBps: 1536 },
      { route: 'application-relay', rttMs: 40, kiBps: 512 },
    ],
    maxMs: 1200, maxRelayBytes: 16384, maxRedundantBytes: 0,
  },
  {
    name: 'short replies still use low latency direct after measuring stream throughput',
    fileBytes: [4096, 8192, 4096, 1024, 1024, 4096, 128000, 786432],
    repeat: 6, commitMs: 8,
    paths: [
      { route: 'direct', rttMs: 10, kiBps: 512 },
      { route: 'application-relay', rttMs: 80, kiBps: 8192 },
    ],
    maxMs: 1250, maxRelayBytes: 5440000, maxRedundantBytes: 0,
  },
  {
    name: 'a lower latency relay cannot claim a bulk block on slow timed replies',
    fileBytes: [4096, 8192, 4096, 1024, 1024, 4096, 128000, 1048576],
    repeat: 1, commitMs: 71,
    paths: [
      { route: 'direct', rttMs: 60, kiBps: 1536 },
      { route: 'application-relay', rttMs: 40, kiBps: 512 },
    ],
    maxMs: 1300, maxRelayBytes: 160000, maxRedundantBytes: 0,
  },
  {
    name: 'coalesced relay replies retain their head start through fast commits',
    fileBytes: [128000, 1024, 4096, 4096, 1024, 1024, 1048576],
    repeat: 1, commitMs: 8,
    paths: [
      { route: 'direct', rttMs: 20, kiBps: 1024 },
      { route: 'application-relay', rttMs: 40, kiBps: 8192 },
    ],
    maxMs: 450, maxRedundantBytes: 0,
  },
]
