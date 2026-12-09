// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const { cpSync, mkdirSync, mkdtempSync, renameSync, rmSync } = require('node:fs');
const { spawnSync } = require('node:child_process');
const path = require('node:path');
const { executableName, supported, target } = require('../extension/runner-platform');
const { version } = require('../package.json');

if (!supported) {
  throw new Error(`Agent Dashboard has no runner for ${target}.`);
}

const root = path.resolve(__dirname, '..');
const runner = path.join('dist', executableName);
const packaging = process.argv.includes('--package');
const env = {
  ...process.env,
  CGO_ENABLED: '1',
  GOOS: process.platform === 'win32' ? 'windows' : process.platform,
  GOARCH: process.arch === 'x64' ? 'amd64' : 'arm64'
};
if (env.GOARCH === 'amd64') env.GOAMD64 = 'v1';

const linkerFlags = [`-X=agentdashboard/internal/dashboard.Version=${version}`];
const buildFlags = ['-trimpath'];
if (packaging && process.platform === 'linux') {
  env.CC ||= 'musl-gcc';
  // Keep SQLite's CGO build and use Go's native resolver and user lookup.
  buildFlags.push('-tags=netgo,osusergo');
}
if (packaging && process.platform === 'darwin') env.MACOSX_DEPLOYMENT_TARGET = '12.0';
if (packaging && process.platform !== 'darwin') {
  linkerFlags.push('-linkmode=external', '-extldflags=-static');
}
const dist = path.join(root, 'dist');
mkdirSync(dist, { recursive: true });

if (packaging) {
  const stage = mkdtempSync(path.join(dist, '.vsix-'));
  try {
    // Package the freshly built executable in isolation from other dist outputs.
    const stagedRunner = path.join(stage, runner);
    mkdirSync(path.dirname(stagedRunner));
    buildRunner(stagedRunner);
    const assets = ['package.json', 'extension', 'media', 'templates', 'README.md',
      'LICENSE.txt', 'THIRD_PARTY_NOTICES.txt', 'licenses'];
    for (const entry of assets) {
      cpSync(path.join(root, entry), path.join(stage, entry), { recursive: true });
    }
    const filename = `agent-dashboard-${target}.vsix`;
    const stagedPackage = path.join(stage, filename);
    run(process.execPath, [require.resolve('@vscode/vsce/vsce'), 'package', '--target', target,
      '--out', stagedPackage, '--no-dependencies', '--allow-missing-repository'], stage);
    renameSync(stagedRunner, path.join(root, runner));
    renameSync(stagedPackage, path.join(dist, filename));
    console.log(`VSIX ready at ${path.join('dist', filename)}`);
  } finally {
    rmSync(stage, { recursive: true, force: true });
  }
} else {
  buildRunner(path.join(root, runner));
}

function buildRunner(output) {
  run('go', ['build', ...buildFlags, '-ldflags', linkerFlags.join(' '), '-o', output, './cmd/agent-dashboard-runner'], root, env);
}

function run(command, args, cwd, env = process.env) {
  const result = spawnSync(command, args, { cwd, stdio: 'inherit', env });
  if (result.error) throw result.error;
  if (result.status !== 0) throw new Error(`${command} exited with ${result.signal || result.status}`);
}
