'use strict';

const { mkdirSync } = require('node:fs');
const { spawnSync } = require('node:child_process');
const path = require('node:path');
const { executableName, supported, target } = require('../extension/runner-platform');

if (!supported) {
  throw new Error(`Agent Dashboard has no runner for ${target}.`);
}
mkdirSync('dist', { recursive: true });
run('go', ['build', '-trimpath', '-o', path.join('dist', executableName), './cmd/agent-dashboard-runner'],
  { ...process.env, CGO_ENABLED: '1' });

if (process.argv.includes('--package')) {
  run(process.execPath, [require.resolve('@vscode/vsce/vsce'), 'package', '--target', target,
    '--out', path.join('dist', `agent-dashboard-${target}.vsix`), '--no-dependencies', '--allow-missing-repository']);
}

function run(command, args, env = process.env) {
  const result = spawnSync(command, args, { stdio: 'inherit', env });
  if (result.error) throw result.error;
  if (result.status !== 0) process.exit(result.status ?? 1);
}
