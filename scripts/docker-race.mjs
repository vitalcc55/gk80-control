import { spawn, spawnSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { copyFileSync, lstatSync, mkdirSync, mkdtempSync, rmSync } from 'node:fs';
import { dirname, isAbsolute, join, relative, resolve, sep } from 'node:path';
import { root } from './quality-process.mjs';

const image = 'golang:1.27.3-bookworm@sha256:dc0963f32053e4bc451d24d87e3892d42d01021b61f093e98eb95c0352bb84b0';
if (process.argv.length !== 2) throw new Error('Usage: node scripts/docker-race.mjs');
const base = join(root, '.tmp', '.codex');
mkdirSync(base, { recursive: true });
const snapshot = mkdtempSync(join(base, 'docker-race-'));
const name = `gk80-race-${randomUUID()}`;
let child;
let interrupted = false;

function docker(args, options = {}) {
  const result = spawnSync('docker', args, { encoding: 'utf8', ...options });
  if (result.error) throw result.error;
  return result;
}

function cleanup() {
  const inspected = docker(['inspect', '--format', '{{.Name}}', name]);
  if (inspected.status === 0) {
    const removed = docker(['rm', '-f', name]);
    if (removed.status !== 0) throw new Error(`Could not remove own container ${name}: ${removed.stderr}`);
  } else if (!/no such (?:object|container)/i.test(inspected.stderr)) {
    throw new Error(`Could not inspect own container ${name}: ${inspected.stderr}`);
  }
  rmSync(snapshot, { recursive: true });
}

for (const signal of ['SIGINT', 'SIGTERM']) {
  process.on(signal, () => {
    interrupted = true;
    if (child) child.kill(signal);
  });
}

try {
  const files = spawnSync('git', ['ls-files', '-z', '--cached', '--others', '--exclude-standard'], { cwd: root, encoding: 'utf8' });
  if (files.status !== 0) throw new Error(`Cannot list source files: ${files.stderr}`);
  for (const file of new Set(files.stdout.split('\0').filter(Boolean))) {
    const source = resolve(root, file);
    const path = relative(root, source);
    if (!path || path === '..' || path.startsWith(`..${sep}`) || isAbsolute(path)) throw new Error(`Invalid source path: ${file}`);
    let entry;
    try { entry = lstatSync(source); } catch (error) {
      if (error.code === 'ENOENT') continue;
      throw error;
    }
    if (!entry.isFile()) throw new Error(`Unsupported source entry: ${file}`);
    const target = join(snapshot, path);
    mkdirSync(dirname(target), { recursive: true });
    copyFileSync(source, target);
  }
  const revision = spawnSync('git', ['rev-parse', 'HEAD'], { cwd: root, encoding: 'utf8' });
  if (revision.status !== 0) throw new Error('Cannot determine revision');
  const status = spawnSync('git', ['status', '--porcelain', '--untracked-files=normal'], { cwd: root, encoding: 'utf8' });
  if (status.status !== 0) throw new Error('Cannot determine worktree status');
  await new Promise((resolvePromise) => setImmediate(resolvePromise));
  if (interrupted) throw new Error('Interrupted before container start');
  console.log(`Source SHA: ${revision.stdout.trim()}; worktree ${status.stdout.trim() ? 'modified' : 'clean'}. Container: ${name}`);
  console.log(`Temporary snapshot: ${snapshot}`);
  console.log('Docker setup uses the pinned Go image and downloads verified Node.js and Go modules; no persistent test cache is created.');
  const args = ['create', '--rm', '--name', name, '--label', 'gk80.owner=docker-race', '--platform', 'linux/amd64', '--mount', `type=bind,src=${snapshot},dst=/source,readonly`, image, 'sh', '/source/scripts/docker-race.sh'];
  const created = docker(args);
  if (created.status !== 0) throw new Error(`Cannot create container: ${created.stderr}`);
  await new Promise((resolvePromise) => setImmediate(resolvePromise));
  if (interrupted) throw new Error('Interrupted before container start');
  const code = await new Promise((resolvePromise, reject) => {
    child = spawn('docker', ['start', '--attach', name], { cwd: root, stdio: 'inherit' });
    child.on('error', reject);
    child.on('close', (status) => resolvePromise(status ?? 1));
  });
  if (interrupted || code !== 0) process.exitCode = code || 1;
} finally {
  try { cleanup(); } catch (error) {
    console.error(`Cleanup failed: ${error.message}. Inspect only ${name} and ${snapshot}.`);
    process.exitCode = 1;
  }
}
