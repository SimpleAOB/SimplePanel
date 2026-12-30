// Shared by the pages that chart a service's resource use.

export const ranges = [
  ['1h', '1 hour'],
  ['6h', '6 hours'],
  ['24h', '24 hours'],
  ['7d', '7 days'],
  ['30d', '30 days'],
];

// Ranges whose x axis needs dates, not only times.
export const isLong = (range) => range === '7d' || range === '30d';

// A service's limits over all its replicas, from GET /apps/:id/metrics:
// memory in bytes and CPU as a percentage of the server. 0 = no limit.
export const memLimitOf = (m) => (m?.memoryLimitMb ? m.memoryLimitMb * 1048576 * Math.max(1, m.replicas || 1) : 0);
export const cpuLimitOf = (m) =>
  !m?.cpuLimit || !m?.host?.cpus ? 0 : (m.cpuLimit * Math.max(1, m.replicas || 1) * 100) / m.host.cpus;
