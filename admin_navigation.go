package main

const adminNavigation = `
<style>
.wrap.console{max-width:1260px}
.console .topbar{margin-bottom:22px}
.console [data-report]:not(dialog *),.console [hidden]{display:none!important}
.workspace{display:grid;grid-template-columns:196px minmax(0,1fr);gap:24px;align-items:start}
.sidebar{position:sticky;top:14px;display:grid;gap:4px;max-height:calc(100vh - 28px);overflow:auto}
.sidebar small{font-size:12px;color:#586880;font-weight:700;margin:18px 12px 4px}
.sidebar small:first-child{margin-top:0}
.sidebar a{color:#33445e;font-size:14px;padding:11px 13px;border-radius:10px;font-weight:650;text-decoration:none}
.sidebar a:hover,.report-link:hover{background:#e8eff9}
.sidebar a[aria-current]{background:#193e77;color:white}
.console :focus-visible{outline:3px solid #458af0;outline-offset:2px}
.console main,.console .card,.console .form-grid>*{min-width:0;overflow-wrap:anywhere}
.console main h2.page-name{font-size:23px;letter-spacing:-.04em;margin:0 0 5px}
.page-intro{margin:0 0 18px;font-size:14px;color:#52637b}
.console .card-sub,.console .list-clean,.console .ai-note{font-size:13px;line-height:1.7}
.console .card-sub{color:#53647a}
.console .card{border-radius:16px;box-shadow:0 2px 5px #25365606}
.console .stat-grid{grid-template-columns:repeat(auto-fit,minmax(136px,1fr));gap:10px}
.console .stat-box{background:#f5f8fc;border:1px solid #e7edf5}
.console .stat-box strong{font-size:18px;white-space:normal}
.console .guide,.console form p.card-sub,.console form .list-clean{border-radius:10px;padding:12px 15px;background:#f1f6fd;color:#3c526e;font-size:13px;line-height:1.7;margin:14px 0}
.console form .list-clean{padding-left:26px}
.guide strong{display:block;color:#204a85;margin-bottom:4px}
.console .report-grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:12px;margin:14px 0 22px}
.console .report-link{display:flex;align-items:center;text-align:left;justify-content:space-between;gap:10px;border-radius:13px;padding:16px 18px;background:white;border:1px solid #dce4ef;color:#19365e;font-size:15px;width:100%;white-space:normal}
.console .report-link:hover{border-color:#83a9df;background:#f8fbff}
.report-link small{display:block;font-size:12px;line-height:1.5;margin-top:5px;color:#586880;font-weight:500}
.report-link::after{content:"↗";color:#2861b3}
.console .quick{font-size:13px;color:#235ba6;background:#edf4ff;border:0;padding:9px 12px}
.console .save-bar{position:sticky;bottom:8px;z-index:3;padding:14px;border-radius:14px;background:#fff;border:1px solid #d5dfec;box-shadow:0 4px 22px #18385a15;margin-top:16px}
.save-bar .btn-row{align-items:center;justify-content:space-between;margin:0}
.save-bar .check{margin:0 0 10px}
.console .save-bar label.check{margin-top:0}
.console .save-bar span{font-size:12px;color:#475972}
.console #trade-form>div[data-view]>label.field:not(:has(input)){font-size:16px;display:block;border-bottom:1px solid var(--line);margin-top:22px;padding-bottom:8px}
.console .emergency{border-top:1px solid #eee1e4;margin-top:20px;padding-top:14px}
.console dialog{border:0;border-radius:20px;width:min(1020px,94vw);padding:0;background:#f4f7fb;color:var(--text);max-height:88dvh;box-shadow:0 18px 80px #0e203d44}
.console dialog::backdrop{background:#0f203c82}
body:has(dialog[open]){overflow:hidden}
.dialog-top{display:flex;justify-content:space-between;align-items:center;position:sticky;top:0;background:white;padding:14px 20px;border-bottom:1px solid var(--line);z-index:6}
.dialog-top h2{font-size:17px;margin:0}
.console [data-report]{padding:18px;overflow-wrap:anywhere;min-width:0}
.console [data-report]>.card:last-child{margin-bottom:0}
.console dialog .card{overflow-x:auto}
.console dialog .card>table{min-width:600px}
.console .card-head .btn-row{margin:0}
.console .report-head{font-size:16px;margin:24px 0 8px}
.console select{max-width:100%}
.console .card>.report-head:first-child{margin-top:0}
.console #simulation select,.console #simulation input{width:100%;margin-top:6px;border:1px solid #cbd5e1;border-radius:10px;padding:10px;background:white;font:inherit}
.console #simulation{margin-bottom:18px}
.console .simulation-table{width:100%;border-collapse:collapse;text-align:right;font-size:14px}
.simulation-table :is(td,th){padding:12px 8px;border-bottom:1px solid var(--line);white-space:nowrap}
.simulation-table :is(td,th):first-child{text-align:left}
.console .report-link[data-open=simulation]{grid-column:1/-1}
.console .card .stat-grid .stat-box strong{font-size:16px}
.console .guide summary{font-weight:700;cursor:pointer}
.console .sidebar .emergency-link[aria-current]{outline:2px solid #d64a60}
.console .sidebar+.admin-body{min-width:0}
.console .link-row{display:flex;gap:8px;flex-wrap:wrap;margin:12px 0}
.console .link-row a{color:#205ba9;font-size:14px;font-weight:650}
.console .form-grid{grid-template-columns:repeat(2,minmax(0,1fr))}
.console .sidebar .emergency-link{color:#b91c39;background:#ffeef1;margin-top:14px}
@media(max-width:800px){
.workspace{display:block}
.sidebar{position:static;display:grid;grid-template-columns:repeat(3,minmax(0,1fr));margin-bottom:20px;max-height:none;overflow:visible}
.sidebar a{padding:10px 2px;text-align:center;font-size:13px;background:white}
.sidebar small{display:none}
.console .sidebar .emergency-link{margin:0}
.console .stat-grid{grid-template-columns:repeat(2,minmax(0,1fr))}
.console .topbar{align-items:flex-start}
.console .card{padding:16px}
.console [data-report]{padding:10px}
.console .save-bar{bottom:0}
}
@media(max-width:580px){
.console .form-grid,.console .report-grid{grid-template-columns:minmax(0,1fr)}
.console .save-bar .primary{width:100%}
.console .save-bar{padding:10px}
.console .report-grid{gap:8px}
.console .report-link{padding:12px}
.console .ai select,.console .ai input:not([type=checkbox],[type=radio]){min-width:0;max-width:100%}
}
</style>
<div class="workspace">
<nav class="sidebar" aria-label="관리 메뉴">
<small>운영</small>
<a href="#overview">운영 현황</a>
<a href="#reports">결과 조회</a>
<small>거래 설정</small>
<a href="#limits">거래 모드·한도</a>
<a href="#entry">매수 조건</a>
<a href="#exit">매도·손실 관리</a>
<small>연결 설정</small>
<a href="#models">AI 모델</a>
<a href="#access">API 키·토큰</a>
<a href="#emergency" class="emergency-link">긴급 제어</a>
</nav>
<main class="admin-body">
<div data-report="simulation" data-title="매수 전략 모의 비교">
<section class="card">
<div class="guide"><strong>조회 전용</strong>저장된 매수 신호를 재생합니다. 현재 설정의 손절·익절과 왕복 비용을 적용하며, 실제 주문과 거래 설정은 변경되지 않습니다.</div>
<form id="simulation">
<div class="form-grid">
<label class="field">시작일<input type="date" name="from" required></label>
<label class="field">종료일<input type="date" name="to" required></label>
<label class="field">비교 전략<select name="filter"><option value="adaptive">종합 점수와 위험 관리</option><option value="trend">가격 상승 추세</option><option value="reference">상승 추세 + 평균 가격 기준</option><option value="volume">평균 가격 기준 + 상대 거래량</option></select></label>
<label class="field">신호 출처<select name="mode"><option value="">전체 모드</option><option value="paper">모의투자</option><option value="live">실거래</option></select></label>
<label class="field">매수 전 관찰 시간<select name="wait"><option value="3">3분</option><option value="5">5분</option></select></label>
<label class="field">신호 후 평가 종료<select name="horizon"><option value="60">60분</option><option value="30">30분</option><option value="15">15분</option><option value="10">10분</option></select></label>
</div>
<p class="card-sub" id="method-hint"></p>
<button class="primary" type="submit">모의 결과 조회</button></form>
<section id="buy-reviews" hidden>
<h3>동일 신호 매수 판정</h3><p class="card-sub"></p>
<div style="overflow:auto;max-height:480px"><table class="simulation-table"><thead><tr><th>신호 (한국 시간)</th><th>종목</th><th>신호가 → 재조회</th><th>당일 추세 · 손익비</th><th>기존 모의</th><th>개선 판정</th><th>주문 시도 / 체결 확인</th><th>사후 등락</th></tr></thead><tbody></tbody></table></div>
<h3>저장된 가격 경로 모의 비교</h3></section>
<div role="status" id="simulation-summary"></div>
<div id="simulation-output" hidden>
<div style="overflow:auto"><table class="simulation-table"><thead><tr><th>전략</th><th>진입</th><th>승률</th><th>손절</th><th>평균 순수익률</th></tr></thead><tbody></tbody></table></div>
<p class="card-sub">평균은 진입한 신호만 계산합니다. 신호당 차이는 매수하지 않은 신호를 0%로 포함합니다. 평가 종료까지 분 단위 기록이 부족한 신호는 양쪽에서 제외합니다.</p>
</div></section></div>
<div data-view="overview">
<h2 class="page-name">운영 현황</h2>
<p class="page-intro">현재 적용된 거래 설정과 주문 상태를 확인합니다. 시각은 한국 시간 기준입니다.</p>
</div>
<div data-view="reports">
<h2 class="page-name">결과 조회</h2>
<p class="page-intro">항목을 선택하면 상세 기록이 열립니다. 조회 중에도 입력한 설정은 유지됩니다.</p>
<h3 class="report-head">종목 선정과 매수 판단</h3>
<div class="report-grid">
<button type="button" class="report-link" data-open="simulation"><span>매수 전략 모의 비교<small>같은 가격 경로에서 즉시 매수와 관찰 후 매수의 성과 비교</small></span></button>
<button type="button" class="report-link" data-open="morning"><span>오전 종목 추천<small>개장 전 추천 종목과 선정 근거</small></span></button>
<button type="button" class="report-link" data-open="candidates"><span>매수 후보와 시장 지수<small>선정 주체별 후보와 지수 회복폭</small></span></button>
<button type="button" class="report-link" data-open="retry"><span>매수 재검토<small>유보된 신호의 회차별 판단 근거</small></span></button>
<button type="button" class="report-link" data-open="quant"><span>매수 지표와 체결 성과<small>판단 시점 지표와 실제 체결 결과 비교</small></span></button>
</div>
<h3 class="report-head">거래 성과와 운영 기록</h3>
<div class="report-grid">
<button type="button" class="report-link" data-open="performance"><span>거래 성과<small>후보 선정 주체별 성과와 매도·보유 평가</small></span></button>
<button type="button" class="report-link" data-open="shadow"><span>수익 보호 모의 평가<small>본전 손절 관찰과 조기 매도 전략 비교</small></span></button>
<button type="button" class="report-link" data-open="cost"><span>AI 사용 비용<small>조직 사용액과 추정 잔액</small></span></button>
<button type="button" class="report-link" data-open="logs"><span>엔진 로그<small>최근 실행 기록 50줄</small></span></button>
</div>
</div>
`

const adminController = `
</main></div>
<script>
(()=>{
const root=document.querySelector('.console'), form=document.getElementById('trade-form');
const all=selector=>Array.from(root.querySelectorAll(selector));
const links=all('.sidebar a'), panels=all('[data-view]');
const reports=new Map();
for(const body of all('[data-report]')){
 const key=body.dataset.report;
 if(!body.textContent.trim()) body.textContent='아직 표시할 기록이 없습니다.';
 const dialog=document.createElement('dialog');
 const header=document.createElement('div'),title=document.createElement('h2'),close=document.createElement('button');
 header.className='dialog-top';title.id='title-'+key;title.textContent=body.dataset.title;
 dialog.setAttribute('aria-labelledby',title.id);
 close.type='button';close.textContent='닫기';close.autofocus=true;
 close.onclick=()=>dialog.close();
 dialog.onclick=e=>{if(e.target===dialog)dialog.close()};
 header.append(title,close);dialog.append(header,body);root.append(dialog);reports.set(key,dialog);
}
for(const button of all('[data-open]')){
 const d=reports.get(button.dataset.open);
 if(!d)continue;
 button.setAttribute('aria-haspopup','dialog');
 button.onclick=()=>{d.showModal();d.scrollTop=0};
}

function change(){
 let page=location.hash.slice(1);
 if(!links.some(a=>a.hash==='#'+page)) page='overview';
 const active=page==='emergency'?'overview':page;
 for(const a of links){
 if(a.hash==='#'+page)a.setAttribute('aria-current','page');else a.removeAttribute('aria-current');
 }
 for(const p of panels)p.hidden=!p.dataset.view.split(' ').includes(active);
 for(const d of reports.values())if(d.open)d.close();
 window.scrollTo(0,0);
 if(page==='emergency')document.getElementById('emergency').scrollIntoView({block:'center'});
}
window.addEventListener('hashchange',change);
const live=form.querySelector('[name=confirm_live]');
function update(){
 const enabled=form.elements.mode.value==='live';
 live.closest('label').hidden=!enabled;
 live.required=enabled;
 if(!enabled)live.checked=false;
 const mode=form.elements.mode.value;
 document.getElementById('save-scope').textContent=({live:'실거래',paper:'모의투자',off:'꺼짐'})[mode]+' · 거래 설정 3개 메뉴가 함께 저장됩니다.';
}
form.addEventListener('change',update);
form.addEventListener('invalid',e=>{
 const group=e.target.closest('[data-view]');
 if(group&&group.hidden){location.hash=group.dataset.view;change()}
},true);
for(const label of all('label.field')){
 const el=label.nextElementSibling;
 if(el&&el.matches('input,select,textarea')&&el.name&&!label.control){
 if(!el.id)el.id='field-'+el.name;
 label.htmlFor=el.id;
 }
}
const sim=document.getElementById('simulation'),summary=document.getElementById('simulation-summary'),output=document.getElementById('simulation-output');
const kstDay=days=>new Date(Date.now()+9*3600000-days*86400000).toISOString().slice(0,10);
sim.elements.from.value=kstDay(6);sim.elements.to.value=kstDay(0);
let request;
const reviewBox=document.getElementById('buy-reviews');
function showBuyReviews(rows){
 const body=reviewBox.querySelector('tbody');body.replaceChildren();
 const names={BUY:'승인',REJECT:'거절',WAIT:'관망',RECHECK:'재검토',MISSING:'미수집'};
 const label=d=>(names[d.Action]||'판정 미완료')+' · '+d.Reason;
 let compared=0,diff=0;
 for(const x of rows){
 const row=body.insertRow();
 if([x.Shadow,x.Improved].every(d=>d.Action&&d.Action!=='MISSING')){compared++;if(x.Shadow.Action!==x.Improved.Action){diff++;row.style.background='var(--soft,#eff6ff)'}}
 for(const v of [x.Time+' · '+x.Mode,x.Symbol,x.Price.toLocaleString()+' → '+(x.Quote?x.Quote.toLocaleString():'—'),x.Phase+' · '+(x.Ratio==null?'—':x.Ratio.toFixed(2)+'배'),label(x.Shadow),label(x.Improved),x.Sent+' / '+x.Fill+' '+x.Order,x.Path||'—']){
 const cell=row.insertCell();cell.textContent=v;cell.style.cssText='white-space:normal;min-width:135px;text-align:left;vertical-align:top';
 }
 row.title=x.ID;
 if(x.Votes){const detail=document.createElement('details'),head=document.createElement('summary');head.textContent='역할별 근거';detail.append(head);for(const vote of x.Votes){const p=document.createElement('p');p.textContent=vote.Role+' · '+label(vote);detail.append(p)}row.cells[5].append(detail)}
 }
 reviewBox.querySelector('p').textContent='전체 '+rows.length+'건 · 비교 가능 '+compared+'건 · 판정 차이 '+diff+'건. 기간과 모드만 적용합니다. 손익비는 전고점까지 상승 여력을 손절폭으로 나눈 값입니다.';
 reviewBox.hidden=false;
}
function resetSim(){
 reviewBox.hidden=true;
 if(request)request.abort();
 sim.querySelector('button').disabled=false;output.hidden=true;summary.textContent='';
 document.getElementById('method-hint').textContent={
 adaptive:'100점 중 기본 85점 이상이면 다음 분에 매수합니다. 3분 관찰 시 조건에 따라 5분까지 재검토합니다. 연속 손절은 진입을 제한하며, 30분 정체 청산까지 보려면 평가 종료를 60분으로 선택하세요.',
 trend:'신호가를 넘고 최근 두 구간에 하락이 없으며 마지막 가격이 오른 경우 다음 분에 매수합니다.',
 reference:'상승 추세에 더해 거래량 가중 평균가(VWAP)와 단기 이동평균(EMA5) 이상이어야 합니다.',
 volume:'평균 가격과 추세 조건을 충족하고 상대 거래량이 1.2배 이상인 경우만 매수합니다.'
 }[sim.elements.filter.value];
}
resetSim();sim.oninput=resetSim;
sim.onsubmit=async e=>{
 e.preventDefault();resetSim();
 const ctrl=request=new AbortController(),button=sim.querySelector('button');
 button.disabled=true;summary.textContent='기록을 비교하고 있습니다…';
 try{
 const query=new URLSearchParams(new FormData(sim));query.set('format','entry_shadow');
 const res=await fetch('?'+query,{cache:'no-store',signal:ctrl.signal});
 if(!res.ok)throw Error(res.status===401?'관리자 로그인이 필요합니다.':'날짜 순서와 조회 기간을 확인하세요. 최대 120일까지 조회할 수 있습니다.');
 const data=await res.json(),s=data.summary;
 if(ctrl.signal.aborted)return;
 showBuyReviews(data.buyReviews||[]);
 summary.textContent='전체 '+data.count+'건 · 비교 가능 '+s.complete+'건 · 제외 '+(data.count-s.complete)+'건';
 if(!s.complete){summary.textContent+=' — 비교할 수 있는 가격 경로가 없습니다.';return}
 summary.textContent+=' · 신호당 차이 '+(s.deltaPerSignalPp>0?'+':'')+s.deltaPerSignalPp.toFixed(2)+'%p';
 const tbody=output.querySelector('tbody');tbody.replaceChildren();
 for(const [name,v] of [['즉시 매수',s.baseline],['선별 종목 즉시 매수',s.baselineOnSelected],['관찰 후 매수',s.shadow]]){
 const row=tbody.insertRow();
 for(const value of [name,v.trades,v.trades?(100*v.wins/v.trades).toFixed(1)+'%':'—',v.stops,v.trades?v.meanNetPct.toFixed(2)+'%':'—'])row.insertCell().textContent=value;
 }
 output.hidden=false;
 }catch(err){if(!ctrl.signal.aborted)summary.textContent=err.message}
 finally{if(request===ctrl)button.disabled=false}
};
setInterval(()=>{
 if(!document.hidden && !reviewBox.hidden && reviewBox.closest('dialog')?.open && sim.elements.to.value===kstDay(0) && !sim.querySelector('button').disabled)sim.requestSubmit();
},60000);
update();change();
})();
</script>
`
