const identChar = /[\p{L}\p{N}_]/u;
const dollarQuote = /\$(?:[\p{L}_][\p{L}\p{N}_]*)?\$/uy;

// The editor selects a candidate statement. The server still validates it before execution.
export function findStatementRange(source, cursor, dbType = 'pgx') {
  const mysql = dbType === 'mysql';
  const postgres = dbType === 'pgx' || dbType === 'kingbase' || dbType === 'opengauss';
  const ranges = [];
  let start = 0;
  let hasSQL = false;
  let quote = '';
  let backslashEscape = false;
  let dollarTag = '';
  let lineComment = false;
  let blockDepth = 0;

  for (let i = 0; i < source.length; i += 1) {
    const c = source[i];
    const next = source[i + 1];
    if (lineComment) {
      if (c === '\n') lineComment = false;
      continue;
    }
    if (blockDepth > 0) {
      if (c === '/' && next === '*') {
        blockDepth += 1;
        i += 1;
      } else if (c === '*' && next === '/') {
        blockDepth -= 1;
        i += 1;
      }
      continue;
    }
    if (quote) {
      if (backslashEscape && c === '\\' && next !== undefined) {
        i += 1;
      } else if (c === quote && next === quote) {
        i += 1;
      } else if (c === quote) {
        quote = '';
      }
      continue;
    }
    if (dollarTag) {
      if (source.startsWith(dollarTag, i)) {
        i += dollarTag.length - 1;
        dollarTag = '';
      }
      continue;
    }
    if ((c === '-' && next === '-') || (mysql && c === '#')) {
      lineComment = true;
      continue;
    }
    if (c === '/' && next === '*') {
      blockDepth = 1;
      i += 1;
      continue;
    }
    if (c === ';') {
      if (hasSQL) ranges.push({ from: start, to: i + 1 });
      start = i + 1;
      hasSQL = false;
      continue;
    }
    if (/\s/.test(c)) continue;

    hasSQL = true;
    if (c === "'" || c === '"' || (mysql && c === '`')) {
      quote = c;
      backslashEscape = c === "'" && (mysql ||
        (postgres && /[Ee]/.test(source[i - 1] || '') && !identChar.test(source[i - 2] || '')));
    } else if (postgres && c === '$' && !identChar.test(source[i - 1] || '')) {
      dollarQuote.lastIndex = i;
      const match = dollarQuote.exec(source);
      if (match) {
        dollarTag = match[0];
        i += dollarTag.length - 1;
      }
    }
  }
  if (hasSQL) ranges.push({ from: start, to: source.length });

  // Keep the current statement at the end of its line, or when the rest is blank.
  const selected = ranges.find((range) => (
    cursor < range.to || (cursor === range.to && /\s/.test(source[cursor] || ''))
  )) || ranges[ranges.length - 1];
  if (!selected) return { from: cursor, to: cursor, sql: '' };
  let { from, to } = selected;
  while (from < to && /\s/.test(source[from])) from += 1;
  while (to > from && /\s/.test(source[to - 1])) to -= 1;
  return { from, to, sql: source.slice(from, to) };
}
