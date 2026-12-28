// Browser commits can expose a bulk frontier before either path returns its
// next fragment. Include framing in the relay budget, even on a winning race.
export const publicationWorkloads = [
  {
    name: 'a staggered reply grants credit without throttling the next direct stream',
    fileBytes: [100, 2000, 40000, 150, 1000, 8000, 200, 8192, 150000, 524288, 1024, 2048, 262144],
    repeat: 1, commitMs: 8,
    paths: [
      { route: 'direct', rttMs: 60, kiBps: 3072 },
      { route: 'application-relay', rttMs: 40, kiBps: 256 },
    ],
    maxMs: 750, maxRelayBytes: 65536, maxRedundantBytes: 0,
  },
  {
    name: 'the next file tail cannot borrow speculative rate headroom',
    fileBytes: [100, 2000, 40000, 150, 1000, 8000, 200, 8192, 150000, 524288, 1024, 2048, 2097152],
    repeat: 1, commitMs: 8,
    paths: [
      { route: 'direct', rttMs: 20, kiBps: 1536 },
      { route: 'application-relay', rttMs: 40, kiBps: 512 },
    ],
    maxMs: 2050, maxRelayBytes: 16384, maxRedundantBytes: 0,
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
