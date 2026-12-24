import { execFile } from 'node:child_process';
import { readFile, stat, writeFile } from 'node:fs/promises';
import { resolve } from 'node:path';
import { promisify } from 'node:util';

const execFileAsync = promisify(execFile);

export async function packRuntimeUstar(root, output, list, paths) {
  await writeFile(list, JSON.stringify(paths), { flag: 'wx', mode: 0o600 });
  await execFileAsync('go', ['run', './internal/cmd/pack-ustar', resolve(root), resolve(list), resolve(output)], {
    cwd: new URL('../packages/proxies-go/', import.meta.url),
  });
  const { size } = await stat(output);
  if (size === 0 || size > 512 * 1024 * 1024) throw new Error('Runtime archive exceeds the size limit.');
  return readFile(output);
}
