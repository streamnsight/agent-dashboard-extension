'use strict';

const { mkdirSync } = require('node:fs');
const { spawnSync } = require('node:child_process');

if (process.platform !== 'darwin' || process.arch !== 'arm64') {
  throw new Error('The pilot runner is built on Apple silicon macOS.');
}
mkdirSync('dist', { recursive: true });
const result = spawnSync('go', ['build', '-trimpath', '-o', 'dist/agent-dashboard-runner', './cmd/agent-dashboard-runner'], {
  stdio: 'inherit', env: { ...process.env, CGO_ENABLED: '1' }
});
if (result.error) throw result.error;
process.exitCode = result.status ?? 1;
