const assert = require('node:assert/strict');
const test = require('node:test');
const vm = require('node:vm');
const fs = require('node:fs');
const html = fs.readFileSync(require.resolve('../internal/server/web/static/index.html'), 'utf8');
const nodes = new Map([...html.matchAll(/id="([^"]+)"/g)].map(([, id]) =>
  [id, {style: {}, addEventListener() {}}]));
const context = {
  document: {getElementById: id => nodes.get(id), addEventListener() {}},
  window: {addEventListener() {}}
};
vm.runInNewContext(html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/loadAll\(\);\s*$/, ''), context);
test('source shares use effective additions including Tab as a separate category', () => {
  const r = {total_added: 4, agent_pure_lines: 1, agent_modified_lines: 1,
    completion_pure_lines: 1, completion_modified_lines: 0, human_pure_lines: 1};
  context.renderOverview(r);
  for (const [id, pct] of [['k-agent-share','50.0%'], ['k-human-pct','25.0%'], ['k-completion-share','25.0%']]) {
    assert.equal(nodes.get(id).textContent, pct);
  }
  assert.equal(nodes.get('bar-agent').style.width, '50.0%');
  assert.equal(nodes.has('k-adoption'), false);
  assert.match(context.renderGroupTable([r], '成员', 'author'), /2 \(50\.0%\)/);
  assert.match(context.renderCommitsTable([r]), /2 \(50\.0%\)/);
  context.renderTrend([{date:'2026-12-16',total_added:4,agent_lines:2,completion_lines:1,human_pure_lines:1}]);
  assert.doesNotMatch(nodes.get('trend-chart').innerHTML, /NaN|undefined/);
});
test('no additions means no percentages', () => {
  context.renderOverview({total_added: 0});
  assert.equal(nodes.get('k-agent-share').textContent, '—');
  assert.equal(nodes.get('bar-agent').style.width, '0%');
});
