let chartKey='', chartIndex=-1;
document.getElementById('chartSymbol').onchange=()=>renderTimeline(currentData);
function renderTimeline(d){
  const select=el('chartSymbol'), body=el('chartBody');
  const stocks=new Map((d.dayTrades||[]).map(t=>[t.symbol,t.name||t.symbol]));
  el('stockChart').hidden=!stocks.size;
  if(!stocks.size)return;
  const previous=select.value;
  const options=Array.from(stocks,([s,n])=>'<option value="'+esc(s)+'">'+esc(n===s?s:n+' · '+s)+'</option>').join('');
  if(select.innerHTML!==options){
    select.innerHTML=options;
    if(stocks.has(previous))select.value=previous;
  }
  const key=d.selectedDate+select.value;
  if(key!==chartKey){chartKey=key;chartIndex=-1;body.scrollLeft=0}
  const chart=d.timeline?.[select.value]||{}, events=chart.Events||[];
  const points=(chart.Prices||[]).slice();
  events.forEach(e=>{if(e.At>=0&&e.Price>0)points.push([e.At,e.Price])});
  points.sort((a,b)=>a[0]-b[0]);
  const clock=t=>t<0?'시각 미기록':new Date(t*1000).toISOString().slice(11,19);
  const won=p=>fmtNum(p)+'원';
  const colors={buy:'#c24135',sell:'#1d4ed8',ai:'#7c3aed',decision:'#087865'};
  const times=points.map(p=>p[0]).concat(events.map(e=>e.At).filter(t=>t>=0));
  const left=Math.min(...times), span=Math.max(60,Math.max(...times)-left);
  const prices=points.map(p=>p[1]), low=Math.min(...prices), high=Math.max(...prices);
  const width=Math.max(620,body.clientWidth-8);
  const x=t=>84+(width-116)*(t-left)/span;
  const y=p=>high===low?94:164-140*(p-low)/(high-low);
  let svg='';
  if(times.length){
    for(const p of new Set([high,Math.round((high+low)/2),low])){
      if(!Number.isFinite(p))continue;
      svg+='<path stroke="#e2e8f0" d="M76 '+y(p)+'H'+width+'"/><text x="70" y="'+(y(p)+4)+'" text-anchor="end">'+won(p)+'</text>';
    }
    for(let i=0;i<=5;i++){
      const t=left+Math.round(span*i/5);
      svg+='<text x="'+x(t)+'" y="190" text-anchor="middle">'+clock(t)+'</text>';
    }
    const path=points.map(([t,p],i)=>(!i||t-points[i-1][0]>180?'M':'L')+x(t)+' '+y(p)).join(' ');
    svg+='<path d="'+path+'" fill="none" stroke="#334e76" stroke-width="2"/>';
    for(const [t,p] of points)svg+='<circle cx="'+x(t)+'" cy="'+y(p)+'" r="2.5" fill="#334e76"><title>'+clock(t)+' · '+won(p)+'</title></circle>';
    const lanes={buy:214,ai:236,sell:258,decision:280};
    for(const [k,l] of Object.entries({buy:'매수',ai:'AI 의견',sell:'매도',decision:'판단'})){
      svg+='<text x="70" text-anchor="end" y="'+(lanes[k]+4)+'" fill="'+colors[k]+'">'+l+'</text><path d="M76 '+lanes[k]+'H'+width+'" stroke="#e2e8f0"/>';
    }
    events.forEach((e,i)=>{
      if(e.At<0)return;
      const cx=x(e.At),cy=lanes[e.Kind],color=colors[e.Kind];
      svg+='<g data-index="'+i+'" style="cursor:pointer"><title>'+clock(e.At)+' · '+esc(e.Label+' '+e.Detail)+'</title><path d="M'+cx+' 14V'+cy+'" stroke="'+color+'" stroke-dasharray="3 4" opacity="'+(chartIndex===i?1:.25)+'"/>';
      if(e.Price)svg+='<circle cx="'+cx+'" cy="'+y(e.Price)+'" r="5" fill="'+color+'"/>';
      svg+='<circle cx="'+cx+'" cy="'+cy+'" r="'+(chartIndex===i?8:5)+'" fill="'+color+'"/></g>';
    });
  }
  const last=points.at(-1);
  const rows=events.map((e,i)=>{
    const p=e.At<0?null:points.findLast(q=>q[0]<=e.At&&e.At-q[0]<=180);
    const price=e.Price?won(e.Price):p?'직전 '+won(p[1])+' ('+clock(p[0])+')':'';
    const change=e.At>=0&&e.Price>0&&last&&last[0]>e.At
      ? ' · 마지막 가격까지 '+fmtPct((last[1]/e.Price-1)*100) : '';
    return '<button type="button" data-index="'+i+'" aria-pressed="'+(i===chartIndex)+'" style="display:block;width:100%;text-align:left;padding:10px;border:0;border-bottom:1px solid var(--line);background:'+(i===chartIndex?'var(--primary-soft)':'transparent')+';color:var(--text);cursor:pointer;white-space:normal;overflow-wrap:anywhere">'+clock(e.At)+'　<b style="color:'+colors[e.Kind]+'">'+esc(e.Label)+'</b>　'+price+change+(e.Detail?'<div class="card-sub">'+esc(e.Detail)+'</div>':'')+'</button>';
  }).join('');
  const top=body.querySelector('.event-list')?.scrollTop||0, scroll=body.firstElementChild?.scrollLeft||0;
  body.innerHTML='<div style="overflow-x:auto">'+(svg?'<svg width="'+width+'" height="296" style="display:block;font:12px sans-serif;fill:#475569" aria-label="가격과 거래 이벤트">'+svg+'</svg>':'')+'</div>'+
    '<div class="card-sub" style="padding:8px">'+esc(d.selectedDate)+' · KST · '+(last?'마지막 기록 '+clock(last[0])+' '+won(last[1]):'가격 기록 없음')+' · 관측가와 신호·체결가 표시 · 3분 초과 공백은 연결하지 않음</div>'+
    '<div class="event-list" style="max-height:220px;overflow:auto;margin-bottom:18px">'+(rows||'기록된 이벤트가 없습니다.')+'</div>';
  body.firstElementChild.scrollLeft=scroll;
  body.lastElementChild.scrollTop=top;
  body.onclick=ev=>{
    const target=ev.target.closest('[data-index]');
    if(!target)return;
    chartIndex=Number(target.dataset.index);
    renderTimeline(d);
    const button=body.lastElementChild.children[chartIndex];
    button.focus({preventScroll:true});
    button.scrollIntoView({block:'nearest'});
    const at=events[chartIndex].At;
    if(at>=0)body.firstElementChild.scrollLeft=x(at)-body.clientWidth/2;
  };
}