import { spawn } from 'node:child_process';
import { createInterface } from 'node:readline';

// Compare the tracked working tree (including staged changes) directly to
// origin/master. A distinct addition marker keeps lines starting with ++.
const diff = spawn('git', [
  'diff', '--no-color', '--no-ext-diff', '--output-indicator-new=>', 'origin/master', '--',
], { stdio: ['ignore', 'pipe', 'inherit'] });
diff.on('close', code => {
  if (code !== 0) process.exitCode = 1;
});

let file;
let number;
for await (const line of createInterface({ input: diff.stdout })) {
  if (line.startsWith('+++ ')) file = line.slice(4);
  if (line.startsWith('@@ ')) number = Number.parseInt(line.split('+')[1], 10);
  if (line.startsWith(' ')) number++;
  if (!line.startsWith('>')) continue;
  for (const [char] of line.matchAll(/[\p{Emoji_Presentation}\uFE0F]/gu)) {
    const point = char.codePointAt(0).toString(16).toUpperCase();
    console.error(`${file}:${number}: Color emoji in diff: U+${point}`);
    process.exitCode = 1;
  }
  number++;
}
