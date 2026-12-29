// Run with node --test tests/timeline.test.js. No browser, credentials or network required.
const test = require('node:test');
const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const {join} = require('node:path');
const vm = require('node:vm');

const source = file => readFileSync(join(__dirname, '..', file), 'utf8');
const today = source('today.go');
const helpers = today.slice(today.indexOf('const esc ='), today.indexOf('const modeLabel ='));
const {comparisonPanel, timelinePlot} = vm.runInNewContext(
  helpers+'\n'+source('timeline.js')+'\n({comparisonPanel, timelinePlot})');
const ui = {overlay:true, stops:true, date:'2026-12-29'};
const chart = {
  Prices:[[32460,105],[32400,100],[33000,108]],
  Events:[{At:32400, Price:100, Kind:'buy', Label:'매수 신호', Detail:'기존'}],
};
const sim = {
  ID:'entry-1', Mode:'live', Qty:5, ActualPnL:-13339, SimPnL:0, Status:'미진입', Note:'<script>',
  Events:[{At:32430, Price:104, Kind:'simWatch', Label:'관찰', Detail:'<img onerror="x">'},
          {At:32460, Price:0, Kind:'simAI', Label:'AI 검토', Detail:'거절'}],
  Stops:[[32400,101],[32460,103]],
};

test('zero is a settled skip, missing P&L stays unknown and multiple entries remain selectable', ()=>{
  const pending = {...sim, ID:'entry-2', Mode:'paper', Status:'대기', SimPnL:null};
  const items = [sim,pending];
  const first = comparisonPanel(items,sim,[]);
  assert.match(first,/실거래/);
  assert.match(first,/>0원</);
  assert.match(first,/\+13,339원/);
  assert.match(first,/&lt;script&gt;/);
  const second = comparisonPanel(items,pending,[{id:pending.ID,buyTime:'2026-12-29 10:22'}]);
  assert.match(second,/기존 모의/);
  assert.match(second,/value="entry-2" selected>2번 · 10:22/);
  assert.equal(second.match(/>—</g).length,2);
  assert.doesNotMatch(second,/\+13,339원/);
});

test('the overlay never adds synthetic quotes, draws the stepped stop, and honors both switches', ()=>{
  const on = timelinePlot(chart,sim,480,ui);
  const hidden = timelinePlot(chart,sim,480,{...ui,overlay:false});
  const quotePath = plot=>plot.html.match(/d="([ML\d ]+)" fill="none" stroke="#334e76"/)[1];
  assert.equal(quotePath(on),quotePath(hidden));
  assert.equal(quotePath(on).match(/M/g).length,2); // No interpolation over a nine-minute gap.
  assert.match(on.html,/H\d+V\d+" fill="none" stroke="var\(--trail\)"/);
  assert.match(on.html,/&lt;img/);
  assert.doesNotMatch(on.html,/<img/);
  assert.doesNotMatch(hidden.html,/모의 매도선|관찰|AI 검토/);
  const noStops = timelinePlot(chart,sim,480,{...ui,stops:false});
  assert.doesNotMatch(noStops.html,/stroke="var\(--trail\)"/);
  assert.match(noStops.html,/◆ 개선안 · AI 검토/);
});

test('event selection survives added rows and missing times do not receive chart markers', ()=>{
  const event = timelinePlot(chart,sim,480,ui).eventKeys[1];
  const extra = {...chart, Events:[...chart.Events,
    {At:-1, Kind:'decision', Label:'보유', Detail:''},{At:32401, Kind:'ai', Label:'승인', Detail:''}]};
  const view = timelinePlot(extra,sim,960,{...ui,event});
  assert.equal(view.selected,2);
  assert.match(view.html,/data-index="2" aria-pressed="true"/);
  assert.match(view.html,/시각 미기록/);
  assert.equal(view.centers.at(-1),null);
  assert.doesNotMatch(view.html,/<g data-index="4"/);
  assert.doesNotMatch(timelinePlot({},null,480,ui).html,/NaN|Infinity|undefined/);
});
