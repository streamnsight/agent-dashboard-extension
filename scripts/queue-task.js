// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const fs = require('node:fs/promises');
const path = require('node:path');
const { createHash } = require('node:crypto');
const { Runner } = require('../extension/runner');

async function main() {
  const [taskId, ...extra] = process.argv.slice(2);
  if (!taskId || extra.length) throw new Error('Usage: node scripts/queue-task.js TASK-ID');

  const directory = await fs.realpath(process.cwd());
  const runner = new Runner(path.join(__dirname, '..'), () => ({}));
  const project = await runner.call('resolveProject', { path: directory });
  if (!project || path.relative(project.path, directory) !== '') throw new Error('Run this command from the registered project folder.');

  const plan = await fs.readFile(path.join(directory, 'PLAN.md'));
  const revision = createHash('sha256').update(plan).digest('hex');
  await runner.call('queueTask', { projectId: project.id, taskId, revision });
  console.log(`${taskId} is on the board.`);
}

main().catch(error => {
  const missingEndpoint = error.code === 'ENOENT' && path.basename(error.path || '') === 'runner.endpoint';
  console.error(missingEndpoint || (error.syscall === 'connect' && ['ENOENT', 'ECONNREFUSED'].includes(error.code))
    ? 'Start the Agent Dashboard runner and try again.' : error.message);
  process.exitCode = 1;
});
