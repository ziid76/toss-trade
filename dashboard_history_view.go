package main

const historyDialogHTML = `
<dialog id="historyDialog" aria-labelledby="historyTitle">
  <div class="card-head history-head">
    <div><h2 class="card-title" id="historyTitle">전체 누적 상세</h2>
      <div class="card-sub">실거래 · 모의투자 합산 · 매도일 기준</div></div>
    <form method="dialog"><button class="pill" autofocus>닫기</button></form>
  </div>
  <div class="history-body">
    <div class="card-head">
      <div class="scope-title"><h2>최근 30일 추이</h2><span class="card-sub" id="trendDates"></span></div>
      <div class="tabs" id="trendTabs" aria-label="손익 차트 선택">
        <button class="tab active" type="button" data-key="realizedPnL" aria-pressed="true">일별 손익</button>
        <button class="tab" type="button" data-key="cumulativePnL" aria-pressed="false">기간 누적</button>
      </div>
    </div>
    <div class="metrics" id="trendSummary"></div>
    <div id="trendChart">
      <div id="trendReadout" class="num" aria-live="polite"></div>
      <div id="trendPlot" class="num" tabindex="0" role="slider" aria-label="날짜별 실현손익" aria-valuemin="1" aria-valuemax="30"></div>
      <div class="card-sub num" id="trendTicks"></div>
    </div>
    <div class="card-head">
      <div class="scope-title"><h2 id="historyTableTitle">일자별 통계</h2><span class="card-sub" id="historyCount"></span></div>
      <label class="card-sub"><input type="checkbox" id="historyRecent"> 최근 30일만</label>
    </div>
    <div id="historyScroll" tabindex="0">
      <table class="num" aria-labelledby="historyTableTitle">
        <thead><tr><th>일자</th><th>실현손익</th><th>수익률</th><th>승률</th><th>승 / 패 / 무</th>
          <th>매수 건수 · 금액</th><th>매도 건수 · 금액</th><th>신호 매수 / 매도</th></tr></thead>
        <tbody id="historyRows"></tbody>
      </table>
    </div>
    <p class="card-sub">거래나 신호가 기록된 날만 표시합니다. 날짜를 누르면 해당일 거래 내역으로 이동합니다.<br>
    수익률은 매도한 물량의 매수 원금 대비 실현손익입니다. 승률은 청산 건수 중 수익 거래의 비율이며, 부분 매도는 건별로 셉니다.</p>
  </div>
</dialog>`

const historyCSS = `
#historyBtn{background:#294262;color:white;border-color:#526783}
#historyBtn:hover{background:#355477}
#historyDialog{width:min(1040px,96vw);max-width:none;max-height:92vh;max-height:92dvh;border:0;border-radius:18px;color:var(--text);padding:0;overscroll-behavior:contain}
#historyDialog::backdrop{background:#0f172a80}
.history-head{position:sticky;top:0;z-index:4;padding:16px 22px;margin:0;background:white;border-bottom:1px solid var(--line)}
.history-head .card-sub{margin-top:4px}
.history-body{padding:18px 22px}
.history-body label{display:flex;align-items:center;gap:4px;cursor:pointer}
.history-body p{line-height:1.65;margin:12px 0 0;word-break:keep-all}
#trendSummary{background:#f6f8fc;padding:16px;border-radius:13px}
#trendSummary strong{font-size:clamp(16px,2vw,22px)}
#trendChart{margin:16px 0 24px}
#trendChart .card-sub{line-height:1.4}
#trendReadout{display:flex;justify-content:center;gap:6px 16px;flex-wrap:wrap;font-size:13px;min-height:22px}
#trendPlot,#trendTicks{margin-left:76px;margin-right:6px}
#trendPlot{height:150px;position:relative;margin-top:14px;cursor:crosshair;touch-action:pan-y}
#trendPlot svg{position:relative;display:block;width:100%;height:100%}
#trendPlot .axis{position:absolute;left:0;right:0;border-top:1px dashed var(--line);pointer-events:none}
#trendPlot .axis span{position:absolute;right:calc(100% + 9px);transform:translateY(-50%);font-size:11px;color:var(--muted);white-space:nowrap}
#trendPlot .zero{border-top:1px solid #94a3b8}
#trendMarker{position:absolute;top:0;bottom:0;border-left:1px dashed var(--primary);pointer-events:none}
#trendMarker i{position:absolute;width:9px;height:9px;border-radius:50%;background:var(--primary);box-shadow:0 0 0 2px white;transform:translate(-55%,-50%)}
#trendTicks{display:flex;justify-content:space-between;margin-top:10px;font-size:11px}
#historyScroll{overflow:auto;max-height:38vh;border:1px solid var(--line);border-radius:12px}
#historyScroll th,#historyScroll td{text-align:right;white-space:nowrap;padding:10px 9px}
#historyScroll th{position:sticky;top:0;background:#f6f8fc;z-index:2}
#historyScroll tr>:first-child{position:sticky;left:0;text-align:left;border-right:1px solid var(--line)}
#historyScroll th:first-child{z-index:3}
#historyScroll td:first-child{background:white;z-index:1}
#historyScroll tr:hover td{background:var(--primary-soft)}
#historyScroll a{font-weight:600;color:var(--primary);text-underline-offset:3px}
#historyScroll td[colspan]{text-align:center;color:var(--muted);padding:22px 0}
@media(max-width:580px){
 .history-head,.history-body{padding:14px 12px}
 #trendSummary{padding:12px 10px;row-gap:12px}
 #trendPlot,#trendTicks{margin-left:61px}
 #trendPlot .axis span{font-size:10px;right:calc(100% + 5px)}
 #trendReadout{font-size:12px;gap:5px 9px}
 #historyScroll table{font-size:12px}
 #historyScroll th,#historyScroll td{padding:10px 7px}
 .overview .card-head{align-items:flex-start}
 .overview .scope-title{flex-direction:column;gap:4px}
 .overview .actions{flex-direction:column-reverse;align-items:flex-end;gap:4px}
}
`

const historyScript = `
const historyDialog=el('historyDialog');
let trendKey='realizedPnL';
let trendIndex;
let trendY;
let lastHistory;
const winPct=d=>d.sellCount?(100*d.winCount/d.sellCount).toFixed(1)+'%':'—';

function renderHistory(h){
  const snapshot=JSON.stringify(h);
  if(snapshot===lastHistory)return;
  const points=h.recent, count=h.sellCount;
  el('trendDates').textContent=points[0].date+' ~ '+points[points.length-1].date+' KST';
  el('trendSummary').innerHTML=
    metric('30일 실현손익',fmtSignedNum(h.realizedPnL)+'원',h.soldCost>0?'매도 원금 대비 '+fmtPct(100*h.realizedPnL/h.soldCost):'매도 원금 없음',h.realizedPnL)+
    metric('거래 승률',winPct(h),h.winCount+'승 '+h.lossCount+'패 '+(count-h.winCount-h.lossCount)+'무')+
    metric('건당 평균손익',count?fmtSignedNum(h.realizedPnL/count)+'원':'—','청산 '+count+'건',h.realizedPnL)+
    metric('최대 낙폭',count?fmtNum(h.maxDrawdown)+'원':'—','일별 누적 손익 고점 대비',-h.maxDrawdown);
  trendIndex=points.length-1;
  while(count && trendIndex>0 && !points[trendIndex].sellCount)trendIndex--;
  renderTrend();
  renderHistoryTable();
  lastHistory=snapshot;
}

function renderHistoryTable(){
  const h=currentData.history;
  const rows=el('historyRecent').checked?h.days.filter(d=>d.date>=h.recent[0].date):h.days;
  el('historyCount').textContent=rows.length+'일 · 최신순';
  el('historyRows').innerHTML=rows.map(d=>{
    const sold=d.sellCount>0, pnl=d.realizedPnL;
    return '<tr><td><a href="today?date='+encodeURIComponent(d.date)+'#daySection">'+esc(d.date)+'</a></td>'+
      '<td class="'+pnlClass(pnl)+'"><b>'+(sold?fmtSignedNum(pnl)+'원':'—')+'</b></td>'+
      '<td class="'+pnlClass(pnl)+'">'+(sold?fmtPct(d.returnRate):'—')+'</td>'+
      '<td>'+winPct(d)+'</td><td>'+(sold?[d.winCount,d.lossCount,d.sellCount-d.winCount-d.lossCount].join(' / '):'—')+'</td>'+
      '<td>'+d.buyCount+'건 · '+fmtNum(d.buyAmount)+'원</td><td>'+d.sellCount+'건 · '+fmtNum(d.sellAmount)+'원</td>'+
      '<td>'+d.buySignals+' / '+d.sellSignals+'</td></tr>';
  }).join('')||'<tr><td colspan="8">해당 기간에 매매·신호 기록이 없습니다.</td></tr>';
}

function renderTrend(){
  const h=currentData.history, points=h.recent, values=points.map(p=>p[trendKey]);
  const plot=el('trendPlot');
  plot.hidden=el('trendTicks').hidden=!h.sellCount;
  if(!h.sellCount){
    el('trendReadout').textContent='최근 30일간 매도 완료된 거래가 없습니다.';
    return;
  }
  const hi=Math.max(0,...values),lo=Math.min(0,...values);
  const y=v=>hi===lo?50:100*(hi-v)/(hi-lo);
  trendY=values.map(y);
  const zero=y(0);
  const ticks=[0,...[hi,lo].filter(v=>v!==0 && Math.abs(y(v)-zero)>12)];
  let chart=ticks.map(v=>'<div class="axis '+(v===0?'zero':'')+'" style="top:'+y(v)+'%"><span>'+fmtNum(v)+'</span></div>').join('');
  chart+='<svg viewBox="0 0 '+points.length+' 100" preserveAspectRatio="none" aria-hidden="true">';
  if(trendKey==='cumulativePnL'){
    chart+='<polyline fill="none" stroke="var(--primary)" stroke-width="2.5" stroke-linejoin="round" vector-effect="non-scaling-stroke" points="0,'+zero+' '+
      trendY.map((v,i)=>(i+.5)+','+v).join(' ')+'"/>';
  }else{
    chart+=values.map((v,i)=>'<rect x="'+(i+.17)+'" y="'+Math.min(zero,y(v))+'" width=".66" height="'+Math.abs(y(v)-zero)+'" fill="'+(v>0?'var(--pos)':'var(--neg)')+'"/>').join('');
  }
  plot.innerHTML=chart+'</svg><div id="trendMarker"><i></i></div>';
  el('trendTicks').innerHTML=[0,7,14,22,29].map(i=>'<span>'+esc(points[i].date.slice(5).replace('-','/'))+'</span>').join('');
  showPoint(trendIndex);
}

function showPoint(i){
  const points=currentData.history.recent, plot=el('trendPlot');
  trendIndex=Math.max(0,Math.min(i,points.length-1));
  const p=points[trendIndex], marker=el('trendMarker');
  marker.style.left=(trendIndex+.5)*100/points.length+'%';
  marker.firstChild.style.top=trendY[trendIndex]+'%';
  const text=el('trendReadout');
  text.innerHTML='<b>'+esc(p.date)+'</b><span>일별 <b class="'+pnlClass(p.realizedPnL)+'">'+
    (p.sellCount?fmtSignedNum(p.realizedPnL)+'원':'매도 없음')+'</b></span><span>누적 <b class="'+pnlClass(p.cumulativePnL)+'">'+
    fmtSignedNum(p.cumulativePnL)+'원</b></span><span>청산 '+p.sellCount+'건</span>';
  plot.setAttribute('aria-valuenow',trendIndex+1);
  plot.setAttribute('aria-valuetext',text.textContent);
}

function inspectTrend(e){
  const bounds=el('trendPlot').getBoundingClientRect();
  const i=Math.floor((e.clientX-bounds.left)/bounds.width*currentData.history.recent.length);
  if(trendIndex!==i)showPoint(i);
}
el('trendPlot').addEventListener('pointermove',inspectTrend);
el('trendPlot').addEventListener('pointerdown',inspectTrend);
el('trendPlot').addEventListener('keydown',e=>{
  const index={ArrowLeft:trendIndex-1,ArrowDown:trendIndex-1,ArrowRight:trendIndex+1,ArrowUp:trendIndex+1,Home:0,End:currentData.history.recent.length-1}[e.key];
  if(index!==undefined){e.preventDefault();showPoint(index);}
});
el('trendTabs').addEventListener('click',e=>{
  const button=e.target.closest('button');
  if(!button)return;
  selectButton('trendTabs',button);
  trendKey=button.dataset.key;
  renderTrend();
});
el('historyRecent').addEventListener('change',()=>{
  el('historyScroll').scrollTop=0;
  renderHistoryTable();
});
el('historyBtn').addEventListener('click',()=>{
  historyDialog.showModal();
  renderHistory(currentData.history);
});
`
