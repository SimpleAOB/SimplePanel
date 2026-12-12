// Log shipping destination types: labels, defaults and help for the form.

export const logKinds = [
  {
    key: 'loki',
    label: 'Grafana Loki',
    short: 'Loki',
    badge: 'LK',
    urlLabel: 'Loki URL',
    urlHint: 'https://logs-prod-012.grafana.net',
    help: 'Grafana Cloud: copy the URL and user ID from your stack’s Loki details and create an access policy token with logs:write. Self-hosted Loki: its address, e.g. http://loki:3100.',
    auths: ['none', 'basic', 'bearer'],
    defaultAuth: 'basic',
  },
  {
    key: 'syslog',
    label: 'Syslog',
    short: 'Syslog',
    badge: 'SL',
    urlLabel: 'Server (host:port)',
    urlHint: 'logs.example.com:6514',
    help: 'Any RFC 5424 syslog receiver: Papertrail, rsyslog, syslog-ng, Graylog and more. TLS keeps logs private on the way.',
    auths: ['none'],
    defaultAuth: 'none',
  },
  {
    key: 'otlp',
    label: 'OpenTelemetry',
    short: 'OTLP',
    badge: 'OT',
    urlLabel: 'OTLP endpoint',
    urlHint: 'https://otlp.example.com',
    help: 'OTLP over HTTP (JSON): an OpenTelemetry Collector, Grafana Cloud OTLP, Honeycomb, SigNoz, Axiom and others. /v1/logs is added for you.',
    auths: ['none', 'basic', 'bearer', 'header'],
    defaultAuth: 'bearer',
  },
  {
    key: 'http',
    label: 'HTTP (JSON)',
    short: 'HTTP',
    badge: 'JS',
    urlLabel: 'Endpoint URL',
    urlHint: 'https://in.example.com/logs',
    help: 'Posts batches as a JSON array of {time, message, level, project, service, …}. Works with Vector, Fluent Bit and most log services’ HTTP intake.',
    auths: ['none', 'basic', 'bearer', 'header'],
    defaultAuth: 'bearer',
  },
];

export const authLabels = {
  none: 'None',
  basic: 'Username & password',
  bearer: 'Token',
  header: 'Custom header',
};

export function kindOf(key) {
  return logKinds.find((k) => k.key === key) || logKinds[0];
}

export const facilities = [
  [1, 'user'],
  [3, 'daemon'],
  [16, 'local0'],
  [17, 'local1'],
  [18, 'local2'],
  [19, 'local3'],
  [20, 'local4'],
  [21, 'local5'],
  [22, 'local6'],
  [23, 'local7'],
];

export function emptyDestination(kind = 'loki') {
  const k = kindOf(kind);
  return {
    kind: k.key,
    name: k.label,
    enabled: true,
    url: '',
    protocol: 'tls',
    auth: k.defaultAuth,
    username: '',
    header: 'X-Api-Key',
    secret: '',
    tenant: '',
    labels: '',
    framing: 'octet',
    facility: 1,
    caCert: '',
    allApps: true,
    appIds: [],
    builds: true,
    cron: true,
  };
}
