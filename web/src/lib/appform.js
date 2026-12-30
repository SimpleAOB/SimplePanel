import { api } from './api.js';
// Helpers to convert between the API's app object and the form model.

export function emptyForm() {
  return {
    name: '',
    source: 'git',
    image: '',
    gitUrl: '',
    gitBranch: '',
    gitToken: '',
    clearGitToken: false,
    gitProviderId: 0,
    gitRepo: '',
    buildPath: '',
    dockerfile: '',
    buildType: 'auto',
    buildImage: '',
    buildCommand: '',
    outputDir: '',
    spa: false,
    env: '',
    replicas: 1,
    cpuLimit: 0,
    memoryMb: 0,
    command: '',
    volumes: [],
    ports: [],
    registryId: null, // null: let the server pick the login for the image's registry
    healthCheck: 'auto', // zero-downtime updates: 'auto' | 'http' | 'off'
    healthPath: '',
    healthStart: '', // seconds; empty = default
    stopGrace: '', // seconds; empty = default
  };
}

export function formFromApp(a) {
  return {
    ...emptyForm(),
    name: a.name,
    source: a.source,
    image: a.image,
    gitUrl: a.gitUrl,
    gitBranch: a.gitBranch,
    gitProviderId: a.gitProviderId || 0,
    gitRepo: a.gitRepo || '',
    buildPath: a.buildPath,
    dockerfile: a.dockerfile,
    buildType: a.buildType || 'auto',
    buildImage: a.buildImage,
    buildCommand: a.buildCommand,
    outputDir: a.outputDir,
    spa: a.spa,
    env: a.env,
    replicas: a.replicas,
    cpuLimit: a.cpuLimit,
    memoryMb: a.memoryMb,
    command: a.command,
    volumes: a.volumes.map((v) => ({ ...v })),
    ports: a.ports.map((p) => ({ ...p })),
    registryId: a.registryId || 0,
    healthCheck: a.healthCheck || 'auto',
    healthPath: a.healthPath || '',
    healthStart: a.healthStart || '',
    stopGrace: a.stopGrace || '',
  };
}

export function payload(f) {
  return {
    ...f,
    replicas: Number(f.replicas) || 0,
    cpuLimit: Number(f.cpuLimit) || 0,
    memoryMb: Number(f.memoryMb) || 0,
    healthStart: Number(f.healthStart) || 0,
    stopGrace: Number(f.stopGrace) || 0,
    volumes: f.volumes.filter((v) => v.name || v.path).map((v) => ({ name: v.name.trim(), path: v.path.trim() })),
    ports: f.ports
      .filter((p) => p.published || p.target)
      .map((p) => ({ published: Number(p.published), target: Number(p.target), protocol: p.protocol })),
  };
}

// Adds a database's connection URL to an env text, as DATABASE_URL (or
// MONGODB_URI / REDIS_URL).
export async function withDbUrl(env, dbId) {
  const d = await api.get(`/apps/${dbId}`);
  const v = { mongo: 'MONGODB_URI', redis: 'REDIS_URL' }[d.database?.engine] || 'DATABASE_URL';
  const line = `${v}=${d.database.url}`;
  return env && !env.endsWith('\n') ? `${env}\n${line}` : `${env || ''}${line}`;
}
