// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const { createHash } = require('node:crypto');
const { readdirSync, readFileSync } = require('node:fs');
const path = require('node:path');
const { version } = require('../package.json');

const artifactNames = ['darwin-arm64', 'darwin-x64', 'win32-x64', 'linux-x64']
  .map(target => `agent-dashboard-${target}`);
const draftMarker = '<!-- agent-dashboard-desktop-vsix -->';

function readAssets(directory) {
  const entries = readdirSync(directory, { withFileTypes: true });
  if (entries.length !== artifactNames.length ||
      !artifactNames.every(name => entries.some(entry => entry.name === name && entry.isDirectory()))) {
    throw new Error(`Expected the four desktop artifact directories in ${directory}.`);
  }
  const files = new Map();
  for (const artifact of artifactNames) {
    const artifactPath = path.join(directory, artifact);
    const members = readdirSync(artifactPath, { withFileTypes: true });
    const name = `${artifact}.vsix`;
    if (members.length !== 1 || members[0].name !== name || !members[0].isFile()) {
      throw new Error(`Expected only ${name} in ${artifact}.`);
    }
    const bytes = readFileSync(path.join(artifactPath, name));
    if (!bytes.length) throw new Error(`${name} is empty.`);
    files.set(name, { bytes, digest: `sha256:${createHash('sha256').update(bytes).digest('hex')}` });
  }
  return files;
}

function githubRequest(env) {
  if (!env.GITHUB_TOKEN) throw new Error('GITHUB_TOKEN is required to publish the desktop release.');
  const base = `${env.GITHUB_API_URL}/repos/${env.GITHUB_REPOSITORY}/`;
  return async (endpoint, { method = 'GET', data, allowMissing = false } = {}) => {
    const url = new URL(endpoint, base);
    const binary = Buffer.isBuffer(data);
    const response = await fetch(url, {
      method,
      headers: {
        Accept: 'application/vnd.github+json',
        Authorization: `Bearer ${env.GITHUB_TOKEN}`,
        'X-GitHub-Api-Version': '2026-03-10',
        'Content-Type': binary ? 'application/octet-stream' : 'application/json'
      },
      body: binary ? data : JSON.stringify(data)
    });
    if (allowMissing && response.status === 404) return undefined;
    if (!response.ok) {
      throw new Error(`${method} ${url.pathname}${url.search} failed (HTTP ${response.status}): ${await response.text()}`);
    }
    return response.status === 204 ? undefined : response.json();
  };
}

async function findRelease(request, tag) {
  let draft;
  for (let page = 1; ; page += 1) {
    // The release-by-tag endpoint is for published releases. Listing includes drafts.
    const releases = await request(`releases?per_page=100&page=${page}`);
    for (const release of releases) {
      if (release.tag_name !== tag) continue;
      if (!release.draft) return release;
      if (draft) throw new Error(`Multiple drafts exist for ${tag}.`);
      draft = release;
    }
    if (releases.length < 100) return draft;
  }
}

async function hasMatchingTag(request, tag, commit) {
  const ref = await request(`git/ref/tags/${encodeURIComponent(tag)}`, { allowMissing: true });
  if (!ref) return false;
  let { object } = ref;
  while (object.type === 'tag') {
    ({ object } = await request(`git/tags/${object.sha}`));
  }
  if (object.type !== 'commit' || object.sha !== commit) {
    throw new Error(`Existing tag ${tag} does not point to the verified commit ${commit}.`);
  }
  return true;
}

async function publishDesktopRelease(directory, env = process.env) {
  // Actions expression comparisons ignore case. Require the exact branch ref.
  if (env.GITHUB_EVENT_NAME !== 'push' || env.GITHUB_REF !== 'refs/heads/main') return;

  const files = readAssets(directory);
  const request = githubRequest(env);
  const tag = `v${version}`;
  let release = await findRelease(request, tag);
  if (release && !release.draft) {
    console.log(`${tag} is already published at ${release.html_url}`);
    return;
  }
  if (release && !release.body?.includes(draftMarker)) {
    throw new Error(`Draft ${tag} is managed outside the Desktop VSIX workflow.`);
  }

  const tagExists = await hasMatchingTag(request, tag, env.GITHUB_SHA);
  release ??= await request('releases', {
    method: 'POST',
    data: {
      tag_name: tag, name: tag, target_commitish: tagExists ? undefined : env.GITHUB_SHA,
      draft: true, body: draftMarker
    }
  });

  const assetEndpoint = `releases/${release.id}/assets`;
  const assets = await request(assetEndpoint);
  if (assets.some(asset => !files.has(asset.name))) {
    throw new Error(`Draft ${tag} has unexpected assets.`);
  }
  // Restart the draft uploads so the completed set comes from the current workflow run.
  for (const { id } of assets) {
    await request(`releases/assets/${id}`, { method: 'DELETE' });
  }
  for (const [name, file] of files) {
    const upload = new URL(release.upload_url.split('{')[0]);
    upload.searchParams.set('name', name);
    await request(upload, { method: 'POST', data: file.bytes });
  }

  const uploaded = await request(assetEndpoint);
  const complete = uploaded.length === files.size && [...files].every(([name, file]) => {
    const asset = uploaded.find(candidate => candidate.name === name);
    return asset?.state === 'uploaded' && asset.size === file.bytes.length && asset.digest === file.digest;
  });
  if (!complete) {
    throw new Error(`Draft ${tag} does not have all four verified VSIXs.`);
  }

  const notes = await request('releases/generate-notes', {
    method: 'POST', data: { tag_name: tag, target_commitish: env.GITHUB_SHA }
  });
  // Use a matching ref or atomically create it before publishing.
  if (!await hasMatchingTag(request, tag, env.GITHUB_SHA)) {
    await request('git/refs', {
      method: 'POST', data: { ref: `refs/tags/${tag}`, sha: env.GITHUB_SHA }
    });
  }
  const runUrl = `${env.GITHUB_SERVER_URL}/${env.GITHUB_REPOSITORY}/actions/runs/${env.GITHUB_RUN_ID}`;
  const body = `${draftMarker}\n\nDesktop packages verified in [Desktop VSIX run ${env.GITHUB_RUN_ID}](${runUrl}).\n\n${notes.body}`;
  // The verified tag supplies the commit. Explicit targets can trigger a workflow permission check.
  const published = await request(`releases/${release.id}`, {
    method: 'PATCH', data: { name: tag, draft: false, body }
  });
  console.log(`Published ${tag} with four verified VSIXs at ${published.html_url}`);
}

if (require.main === module) {
  publishDesktopRelease(process.argv[2]).catch(error => {
    console.error(error.message);
    process.exitCode = 1;
  });
}

module.exports = { publishDesktopRelease };
