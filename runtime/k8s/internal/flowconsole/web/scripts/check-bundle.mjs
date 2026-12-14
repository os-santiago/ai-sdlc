// Fails the build when the embedded PatternFly bundle would be served
// incompletely or has grown past its budget.
//
// go:embed ui/* silently skips files whose names start with '_' or '.', so
// such a file would build and test fine yet 404 in the running console.
import { readdirSync, readFileSync, statSync } from 'node:fs';
import { join, relative } from 'node:path';
import { fileURLToPath } from 'node:url';
import { gzipSync } from 'node:zlib';

const root = fileURLToPath(new URL('../../ui/pf/', import.meta.url));
const kB = 1000;
const budget = {
  jsRaw: 750 * kB,
  jsGzip: 220 * kB,
  cssRaw: 1400 * kB,
  total: 2600 * kB
};

function walk(dir) {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name);
    return statSync(path).isDirectory() ? walk(path) : [path];
  });
}

const problems = [];
let files;
try {
  files = walk(root);
} catch {
  console.error(`check-bundle: ${root} not found; run npm run build first`);
  process.exit(1);
}
if (!files.some((file) => relative(root, file) === 'index.html')) problems.push('index.html is missing');

const totals = { jsRaw: 0, jsGzip: 0, cssRaw: 0, total: 0 };
for (const file of files) {
  const rel = relative(root, file);
  if (rel.split('/').some((segment) => segment.startsWith('_') || segment.startsWith('.'))) {
    problems.push(`${rel}: names starting with '_' or '.' are not embedded by go:embed`);
  }
  const size = statSync(file).size;
  totals.total += size;
  if (file.endsWith('.js')) {
    totals.jsRaw += size;
    totals.jsGzip += gzipSync(readFileSync(file)).length;
  } else if (file.endsWith('.css')) {
    totals.cssRaw += size;
  }
}

for (const [key, limit] of Object.entries(budget)) {
  const line = `${key}: ${(totals[key] / kB).toFixed(1)} kB (budget ${limit / kB} kB)`;
  if (totals[key] > limit) problems.push(`over budget ${line}`);
  else console.log(line);
}

if (problems.length) {
  for (const problem of problems) console.error(`check-bundle: ${problem}`);
  process.exit(1);
}
console.log(`check-bundle: ${files.length} files OK`);
