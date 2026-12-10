// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const http = require('node:http');

function reviewFixtureTurn(socketPath, data) {
  return new Promise((resolve, reject) => {
    const request = http.request({ socketPath, path: '/turn', method: 'POST', timeout: 3000 }, response => {
      response.setEncoding('utf8');
      let body = '';
      response.on('data', chunk => { body += chunk; });
      response.on('end', () => {
        if (response.statusCode === 200) resolve(JSON.parse(body));
        else reject(new Error(`Fixture turn ${data.thread} returned HTTP ${response.statusCode}\n${body}`));
      });
    });
    request.on('error', reject);
    request.on('timeout', () => request.destroy(new Error('Fixture turn timed out')));
    request.end(JSON.stringify(data));
  });
}

module.exports = { reviewFixtureTurn };
