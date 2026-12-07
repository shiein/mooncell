import assert from 'node:assert/strict';
import test from 'node:test';
import { findStatementRange } from '../src/lib/sql-editor.js';

const ddl = "CREATE TABLE demo (\n  id INTEGER PRIMARY KEY,\n  label TEXT DEFAULT 'one;two'\n);";

test('多行 DDL 后的空行或注释保留最后一条语句', () => {
  const source = ddl + '\n\n; -- 导出结尾\n';
  assert.equal(findStatementRange(source, source.length, 'dm').sql, ddl);
  assert.equal(findStatementRange(source, source.indexOf('label'), 'dm').sql, ddl);
});

test('导出索引可独立定位，行尾的光标保留当前语句', () => {
  const index = 'CREATE INDEX demo_ix ON demo (label);';
  const source = ddl + '\n' + index;
  assert.equal(findStatementRange(source, 0, 'pgx').sql, ddl);
  assert.equal(findStatementRange(source, ddl.length, 'pgx').sql, ddl);
  assert.equal(findStatementRange(source, ddl.length + 1, 'pgx').sql, index);
  assert.equal(findStatementRange(ddl + index, ddl.length, 'pgx').sql, index);
  assert.equal(findStatementRange('-- comment\n;\n', 3, 'pgx').sql, '');
});

test('PG 普通字符串结尾的反斜杠及井号运算符不吞掉后续语句', () => {
  const first = "CREATE TABLE demo (label TEXT DEFAULT '\\', flags INTEGER CHECK ((flags # 1) >= 0));";
  const source = first + '\nSELECT 1;';
  assert.equal(findStatementRange(source, 3, 'pgx').sql, first);
  assert.equal(findStatementRange(source, source.length, 'pgx').sql, 'SELECT 1;');
});

test('PG 转义字符串、dollar quote 与 MySQL 注释中的分号保留在各自的语句内', () => {
  const pg = "SELECT E'it\\'s; OK', $标签$a;b$标签$;";
  const mysql = "# heading;\nCREATE TABLE `log;entry` (s TEXT DEFAULT 'it\\'s; OK');";
  for (const [dbType, first] of [['kingbase', pg], ['mysql', mysql]]) {
    const source = first + '\nSELECT 1;';
    assert.equal(findStatementRange(source, 0, dbType).sql, first);
    assert.equal(findStatementRange(source, source.length, dbType).sql, 'SELECT 1;');
  }
});
