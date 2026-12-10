// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const { createHash } = require('node:crypto');
const { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');
const { load } = require('js-yaml');
const { version } = require('../../package.json');
const { publishDesktopRelease } = require('../../scripts/publish-desktop-release');

const targets = ['darwin-arm64', 'darwin-x64', 'win32-x64', 'linux-x64'];
const filenames = targets.map(target => `agent-dashboard-${target}.vsix`);
const tag = `v${version}`;
const commit = 'a'.repeat(40);
const otherCommit = 'b'.repeat(40);
const repository = 'example/agent-dashboard';
const env = {
  GITHUB_API_URL: 'https://api.github.example',
  GITHUB_SERVER_URL: 'https://github.example',
  GITHUB_REPOSITORY: repository,
  GITHUB_EVENT_NAME: 'push',
  GITHUB_REF: 'refs/heads/main',
  GITHUB_SHA: commit,
  GITHUB_RUN_ID: '12345',
  GITHUB_TOKEN: 'fixture-token'
};
const workflow = load(readFileSync(path.join(__dirname, '../../.github/workflows/desktop-vsix.yml'), 'utf8'));

test('only a successful main push is eligible to publish', () => {
  const job = workflow.jobs.publish;
  assert.equal(job.needs, 'package');
  const fixtures = [
    ['push', 'refs/heads/main', false, 'success', true],
    ['push', 'refs/heads/main', false, 'failure', false],
    ['push', 'refs/heads/main', false, 'cancelled', false],
    ['push', 'refs/heads/main', false, 'skipped', false],
    ['push', 'refs/heads/main', true, 'success', false],
    ['push', 'refs/heads/topic', false, 'success', false],
    ['push', `refs/tags/${tag}`, false, 'success', false],
    ['pull_request', 'refs/pull/1/merge', false, 'success', false],
    ['workflow_dispatch', 'refs/heads/main', false, 'success', false]
  ];
  for (const [event, ref, deleted, result, expected] of fixtures) {
    const context = { 'github.event_name': event, 'github.ref': ref, 'needs.package.result': result };
    const eligible = job.if.split(' && ').every(condition => {
      if (condition === '!github.event.deleted') return !deleted;
      const match = /^(\S+) == '([^']+)'$/.exec(condition);
      assert.ok(match && Object.hasOwn(context, match[1]), `Unexpected condition ${condition}`);
      return context[match[1]] === match[2];
    });
    assert.equal(eligible, expected, `${event} ${ref} ${result}`);
  }
});

test('the four desktop targets upload after verification and feed the serialized publisher', () => {
  assert.deepEqual(workflow.on, ['push', 'pull_request', 'workflow_dispatch']);
  assert.deepEqual(workflow.permissions, { contents: 'read' });
  const { package: build, publish } = workflow.jobs;
  assert.deepEqual(build.strategy.matrix.include.map(entry => entry.target), targets);
  const upload = build.steps.at(-1);
  assert.match(upload.uses, /^actions\/upload-artifact@/);
  assert.equal(upload.if, undefined);
  assert.equal(upload.with.name, 'agent-dashboard-${{ matrix.target }}');
  assert.equal(upload.with.overwrite, true);
  assert.equal(upload.with['if-no-files-found'], 'error');
  const checks = build.steps.slice(-5, -1).map(step => step.run);
  assert.equal(checks[0], 'npm run package');
  assert.match(checks[1], /^python scripts\/verify-vsix\.py /);
  assert.ok(checks.slice(2).every(command => command.includes('npm run test:vscode:package')));

  assert.deepEqual(publish.permissions, { contents: 'write' });
  assert.deepEqual(publish.concurrency, { group: 'desktop-vsix-release', queue: 'max' });
  assert.equal(publish.steps[0].with.ref, '${{ github.sha }}');
  const download = publish.steps.find(step => step.uses?.startsWith('actions/download-artifact@'));
  assert.deepEqual(download.with, { pattern: 'agent-dashboard-*', path: 'dist/release-artifacts' });
  assert.deepEqual(publish.steps.at(-1).env, { GITHUB_TOKEN: '${{ secrets.GITHUB_TOKEN }}' });
  assert.equal(publish.steps.at(-1).run, `node scripts/publish-desktop-release.js ${download.with.path}`);
});

function artifactDirectory(t, names = filenames) {
  const directory = mkdtempSync(path.join(os.tmpdir(), 'dashboard-desktop-release-'));
  t.after(() => rmSync(directory, { recursive: true, force: true }));
  for (const name of names) {
    const artifact = path.join(directory, path.basename(name, '.vsix'));
    mkdirSync(artifact);
    writeFileSync(path.join(artifact, name), `Verified package fixture for ${name}\n`);
  }
  return directory;
}

function githubFixture(t) {
  const state = { calls: [], assets: new Map(), release: undefined, ref: undefined };
  const forbidden = () => new Response('Resource not accessible by integration', { status: 403 });
  let nextAssetId = 1;
  t.mock.method(globalThis, 'fetch', async (url, { method, headers, body }) => {
    assert.equal(headers.Authorization, `Bearer ${env.GITHUB_TOKEN}`);
    const endpoint = url.pathname.replace(`/repos/${repository}/`, '');
    const route = `${method} ${endpoint}`;
    state.calls.push(route);
    switch (route) {
      case 'GET releases':
        return Response.json(state.release ? [state.release] : []);
      case `GET git/ref/tags/${tag}`:
        return state.ref ? Response.json({ object: state.ref }) : new Response(null, { status: 404 });
      case `GET git/tags/${otherCommit}`:
        return Response.json({ object: { type: 'commit', sha: commit } });
      case 'POST releases': {
        assert.equal(state.release, undefined);
        const draft = JSON.parse(body);
        if (state.workflowChangedOnMain && Object.hasOwn(draft, 'target_commitish')) return forbidden();
        state.release = {
          ...draft,
          id: 1,
          upload_url: `https://uploads.github.example/repos/${repository}/releases/1/assets{?name,label}`,
          html_url: `${env.GITHUB_SERVER_URL}/${repository}/releases/tag/${tag}`
        };
        assert.equal(state.release.draft, true);
        return Response.json(state.release, { status: 201 });
      }
      case 'GET releases/1/assets':
        return Response.json([...state.assets.values()]);
      case 'POST releases/1/assets': {
        assert.equal(url.hostname, 'uploads.github.example');
        assert.equal(headers['Content-Type'], 'application/octet-stream');
        const name = url.searchParams.get('name');
        assert.ok(filenames.includes(name));
        assert.equal(state.release.draft, true);
        assert.ok(!state.assets.has(name));
        const id = nextAssetId++;
        if (name === state.failUpload) {
          state.assets.set(name, { id, name, state: 'starter', size: 0 });
          return new Response('Upload failed', { status: 502 });
        }
        const digest = `sha256:${createHash('sha256').update(body).digest('hex')}`;
        const asset = { id, name, state: 'uploaded', size: body.length, digest };
        state.assets.set(name, name === state.corruptUpload ? { ...asset, digest: 'sha256:incorrect' } : asset);
        return Response.json(asset, { status: 201 });
      }
      case 'POST releases/generate-notes':
        assert.deepEqual(JSON.parse(body), { tag_name: tag, target_commitish: commit });
        return Response.json({ body: '## Changes\n\nGenerated release notes' });
      case 'POST git/refs': {
        assert.equal(state.ref, undefined);
        assert.deepEqual(JSON.parse(body), { ref: `refs/tags/${tag}`, sha: commit });
        if (state.workflowChangedOnMain) return forbidden();
        state.ref = { type: 'commit', sha: commit };
        return Response.json({ object: state.ref }, { status: 201 });
      }
      case 'PATCH releases/1': {
        assert.equal(state.release.draft, true);
        assert.ok(state.ref);
        assert.deepEqual([...state.assets.keys()].sort(), [...filenames].sort());
        assert.ok([...state.assets.values()].every(asset => asset.state === 'uploaded'));
        const update = JSON.parse(body);
        if (state.workflowChangedOnMain && Object.hasOwn(update, 'target_commitish')) return forbidden();
        Object.assign(state.release, update);
        return Response.json(state.release);
      }
      default: {
        const deletion = /^DELETE releases\/assets\/(\d+)$/.exec(route);
        assert.ok(deletion, `Unexpected request ${route}`);
        assert.equal(state.release.draft, true);
        const asset = [...state.assets.values()].find(entry => entry.id === Number(deletion[1]));
        assert.ok(state.assets.delete(asset.name));
        return new Response(null, { status: 204 });
      }
    }
  });
  return state;
}

test('publishes four uploaded assets, an exact tag and notes once for the committed version', async t => {
  const directory = artifactDirectory(t);
  const state = githubFixture(t);
  await publishDesktopRelease(directory, env);
  assert.deepEqual(state.ref, { type: 'commit', sha: commit });
  assert.equal(state.release.target_commitish, commit);
  assert.equal(state.release.tag_name, tag);
  assert.equal(state.release.name, tag);
  assert.equal(state.release.draft, false);
  assert.match(state.release.body, /Generated release notes/);
  assert.match(state.release.body, /\/actions\/runs\/12345/);
  assert.equal(state.calls.filter(call => call === 'POST releases/1/assets').length, 4);
  assert.ok(state.calls.lastIndexOf('GET releases/1/assets') < state.calls.indexOf('PATCH releases/1'));

  const afterPublication = state.calls.length;
  await publishDesktopRelease(directory, env);
  await publishDesktopRelease(directory, { ...env, GITHUB_SHA: otherCommit, GITHUB_RUN_ID: '12346' });
  assert.deepEqual(state.calls.slice(afterPublication), ['GET releases', 'GET releases']);
});

test('an ineligible branch and an incomplete artifact set leave GitHub untouched', async t => {
  const state = githubFixture(t);
  const directory = artifactDirectory(t, filenames.slice(0, 3));
  await publishDesktopRelease(directory, { ...env, GITHUB_REF: 'refs/heads/Main' });
  await assert.rejects(publishDesktopRelease(directory, env), /Expected the four desktop artifact directories/);
  assert.deepEqual(state.calls, []);
});

test('an upload failure leaves a retryable draft and rerunning uploads one fresh set', async t => {
  const directory = artifactDirectory(t);
  const state = githubFixture(t);
  const [, rebuilt, failed] = filenames;
  state.failUpload = failed;
  await assert.rejects(publishDesktopRelease(directory, env), /HTTP 502/);
  assert.equal(state.release.draft, true);
  assert.equal(state.ref, undefined);
  assert.equal(state.assets.get(failed).state, 'starter');
  const previousIds = new Set([...state.assets.values()].map(asset => asset.id));

  state.failUpload = undefined;
  writeFileSync(path.join(directory, path.basename(rebuilt, '.vsix'), rebuilt), 'Rebuilt verified package');
  const afterFailure = state.calls.length;
  await publishDesktopRelease(directory, env);
  assert.equal(state.release.draft, false);
  assert.ok([...state.assets.values()].every(asset => !previousIds.has(asset.id)));
  assert.equal(state.calls.slice(afterFailure).filter(call => call === 'POST releases/1/assets').length, 4);
  assert.equal(state.calls.filter(call => call === 'POST releases').length, 1);
});

test('publishes a delayed retry after a maintainer creates the exact historical tag', async t => {
  const directory = artifactDirectory(t);
  const state = githubFixture(t);
  state.failUpload = filenames[1];
  await assert.rejects(publishDesktopRelease(directory, env), /HTTP 502/);
  const draft = state.release;

  state.failUpload = undefined;
  state.workflowChangedOnMain = true;
  await assert.rejects(publishDesktopRelease(directory, env), /POST .*\/git\/refs failed \(HTTP 403\)/);
  assert.equal(draft.draft, true);

  const historicalRef = { type: 'commit', sha: commit };
  state.ref = historicalRef;
  const afterTagCreation = state.calls.length;
  await publishDesktopRelease(directory, env);
  assert.equal(state.release, draft);
  assert.equal(state.release.draft, false);
  assert.equal(state.ref, historicalRef);
  assert.ok(!state.calls.slice(afterTagCreation).includes('POST git/refs'));
});

test('creates a historical draft when the exact tag already exists', async t => {
  const state = githubFixture(t);
  const directory = artifactDirectory(t);
  state.workflowChangedOnMain = true;
  await assert.rejects(publishDesktopRelease(directory, env), /POST .*\/releases failed \(HTTP 403\)/);
  assert.equal(state.release, undefined);

  state.ref = { type: 'commit', sha: commit };
  await publishDesktopRelease(directory, env);
  assert.equal(state.release.tag_name, tag);
  assert.equal(state.release.draft, false);
  assert.ok(!state.calls.includes('POST git/refs'));
});

test('checks the server asset digests before creating the tag or publishing', async t => {
  const state = githubFixture(t);
  state.corruptUpload = filenames[0];
  await assert.rejects(publishDesktopRelease(artifactDirectory(t), env), /does not have all four verified VSIXs/);
  assert.equal(state.release.draft, true);
  assert.equal(state.ref, undefined);
});

test('reuses an existing annotated tag only when it resolves to the tested commit', async t => {
  const state = githubFixture(t);
  const directory = artifactDirectory(t);
  state.ref = { type: 'commit', sha: otherCommit };
  await assert.rejects(publishDesktopRelease(directory, env), /Existing tag.*does not point to the verified commit/);
  assert.equal(state.release, undefined);
  assert.deepEqual(state.calls, ['GET releases', `GET git/ref/tags/${tag}`]);

  const annotated = { type: 'tag', sha: otherCommit };
  state.ref = annotated;
  await publishDesktopRelease(directory, env);
  assert.equal(state.release.draft, false);
  assert.equal(state.ref, annotated);
  assert.ok(!state.calls.includes('POST git/refs'));
});

test('preserves a draft created outside the workflow', async t => {
  const state = githubFixture(t);
  state.release = { tag_name: tag, draft: true, body: 'Handwritten draft' };
  await assert.rejects(publishDesktopRelease(artifactDirectory(t), env), /managed outside the Desktop VSIX workflow/);
  assert.deepEqual(state.calls, ['GET releases']);
});
