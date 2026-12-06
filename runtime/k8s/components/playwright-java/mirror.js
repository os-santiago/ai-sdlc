// Build-time only: serves the checksum-verified browser archives to the
// Playwright installer on 127.0.0.1 (PLAYWRIGHT_DOWNLOAD_HOST), so that
// `install chromium` downloads nothing it has not been pinned to.
//   node mirror.js ROOT PORT
'use strict';
const fs = require('fs');
const http = require('http');
const path = require('path');

const root = path.resolve(process.argv[2]);
const port = Number(process.argv[3]);
http.createServer((request, response) => {
  const name = path.resolve(root, '.' + decodeURIComponent(new URL(request.url, 'http://mirror').pathname));
  if (request.method !== 'GET' || !name.startsWith(root + path.sep) || !fs.existsSync(name) || !fs.statSync(name).isFile()) {
    console.error('mirror: refused ' + request.method + ' ' + request.url);
    response.writeHead(404).end();
    return;
  }
  response.writeHead(200, { 'Content-Length': fs.statSync(name).size, 'Content-Type': 'application/zip' });
  fs.createReadStream(name).pipe(response);
}).listen(port, '127.0.0.1');
