// View state only. The timeline never sends orders, changes settings or requests a model review.
const timelineUI={key:'', tradeID:'', event:'', overlay:true, stops:true};

function comparisonPanel(comparisons, chosen, trades){
  if(!chosen)return '';
  const options=comparisons.map((item,i)=>{
    const trade=trades.find(t=>t.id===item.ID);
    const title=[(i+1)+'번',trade?.buyTime?.slice(11),fmtNum(item.Qty)+'주'].filter(Boolean).join(' · ');
    return '<option value="'+esc(item.ID)+'"'+(item===chosen?' selected':'')+'>'+esc(title)+'</option>';
  });
  const picker=options.length>1?'<select id="chartTrade" aria-label="비교할 개별 거래">'+options.join('')+'</select>':fmtNum(chosen.Qty)+'주';
  const pnl=(label,value)=>'<div>'+label+'<strong class="'+pnlClass(value)+'">'+
    (Number.isFinite(value)?fmtSignedNum(value)+'원':'—')+'</strong></div>';
  const base=chosen.Mode==='live'?'실거래':chosen.Mode==='paper'?'기존 모의':'기존 거래';
  const delta=Number.isFinite(chosen.SimPnL)&&Number.isFinite(chosen.ActualPnL)?chosen.SimPnL-chosen.ActualPnL:null;
  return '<section class="comparison" aria-label="거래별 순손익 비교">'+
    '<div class="toolbar"><b>거래별 순손익</b>'+picker+'<span class="badge">개선안 · '+esc(chosen.Status)+'</span></div>'+
    '<div class="compare-pnl">'+pnl(base,chosen.ActualPnL)+pnl('개선안 모의',chosen.SimPnL)+pnl('개선안 − '+base,delta)+'</div>'+
    '<div class="card-sub">비용 차감 후 금액입니다. 개선안은 실제 주문에 반영되지 않습니다. '+esc(chosen.Note)+'</div></section>';
}

function timelinePlot(chart,comparison,width,ui){
  const sim=ui.overlay?comparison:null;
  const stops=ui.stops?(sim?.Stops||[]):[];
  const events=[...(chart.Events||[]),...(sim?.Events||[])].sort((a,b)=>
    (a.At<0?Infinity:a.At)-(b.At<0?Infinity:b.At));
  const eventKeys=events.map(e=>JSON.stringify([e.Kind,e.At,e.Label,e.Detail]));
  const selected=eventKeys.indexOf(ui.event);
  const clock=t=>t<0?'시각 미기록':new Date(t*1000).toISOString().slice(11,19);
  const won=p=>fmtNum(p)+'원';
  const colors={buy:'#b6382a',sell:'#1d4ed8',ai:'#7c3aed',decision:'#40546e'};
  const simulation=e=>e.Kind.startsWith('sim');
  const color=e=>simulation(e)?'var(--sim)':colors[e.Kind];
  // Keep signals, average fills and hypothetical executions off the observed price line.
  const quotes=(chart.Prices||[]).slice().sort((a,b)=>a[0]-b[0]);
  const timed=events.filter(e=>e.At>=0);
  const times=[...quotes,...stops].map(p=>p[0]).concat(timed.map(e=>e.At));
  const left=Math.min(...times), span=Math.max(60,Math.max(...times)-left);
  const prices=[...quotes,...stops].map(p=>p[1]).concat(timed.filter(e=>e.Price>0).map(e=>e.Price));
  const low=Math.min(...prices), high=Math.max(...prices);
  const x=t=>Math.round(88+(width-122)*(t-left)/span);
  const y=p=>high===low?103:Math.round(184-162*(p-low)/(high-low));
  const lanes={buy:230,ai:254,sell:278,decision:302,sim:326};
  let svg='';
  if(times.length){
    if(prices.length){
      for(const p of new Set([high,(high+low)/2,low])){
        svg+='<path stroke="#e2e8f0" d="M80 '+y(p)+'H'+width+'"/><text x="74" y="'+(y(p)+4)+'" text-anchor="end">'+won(p)+'</text>';
      }
    }
    const ticks=Math.max(1,Math.min(8,Math.floor((width-122)/84)));
    for(let i=0;i<=ticks;i++){
      const t=left+Math.round(span*i/ticks);
      svg+='<text x="'+x(t)+'" y="207" text-anchor="middle">'+clock(t)+'</text>';
    }
    for(const [series,isStop] of [[quotes,false],[stops,true]]){
      const path=series.map(([t,p],i)=>{
        if(!i||t-series[i-1][0]>180)return 'M'+x(t)+' '+y(p);
        return isStop?'H'+x(t)+'V'+y(p):'L'+x(t)+' '+y(p);
      }).join(' ');
      const stroke=isStop?'var(--trail)':'#334e76';
      if(path)svg+='<path d="'+path+'" fill="none" stroke="'+stroke+'" stroke-width="2"'+(isStop?' stroke-dasharray="6 4"':'')+'/>';
      for(const [t,p] of series)svg+='<circle cx="'+x(t)+'" cy="'+y(p)+'" r="'+(isStop?1.5:2.5)+'" fill="'+stroke+'"><title>'+
        (isStop?'모의 매도선 ':'')+clock(t)+' · '+won(p)+'</title></circle>';
    }
    const labels={buy:'매수',ai:'AI 의견',sell:'매도',decision:'판단'};
    if(sim)labels.sim='개선안';
    for(const [k,l] of Object.entries(labels)){
      svg+='<text x="74" text-anchor="end" y="'+(lanes[k]+4)+'" fill="'+(colors[k]||'var(--sim)')+'">'+l+'</text>'+
        '<path d="M80 '+lanes[k]+'H'+width+'" stroke="#e2e8f0"/>';
    }
    const markers=events.map((e,i)=>{
      if(e.At<0)return '';
      const cx=x(e.At),cy=lanes[simulation(e)?'sim':e.Kind],active=i===selected;
      const mark=py=>simulation(e)?'<path d="M'+cx+' '+(py-6)+'l6 6 -6 6 -6 -6Z"/>':
        '<circle cx="'+cx+'" cy="'+py+'" r="5"/>';
      return '<g data-index="'+i+'" fill="'+color(e)+'"><title>'+clock(e.At)+' · '+
        (simulation(e)?'개선안 · ':'')+esc(e.Label+' '+e.Detail)+'</title>'+
        '<path d="M'+cx+' 12V'+cy+'" stroke="'+color(e)+'" stroke-dasharray="3 4" opacity="'+(active?1:.18)+'"/>'+
        (e.Price>0?mark(y(e.Price)):'')+mark(cy)+
        '<circle cx="'+cx+'" cy="'+cy+'" r="9" fill="transparent" stroke="'+(active?color(e):'none')+'"/></g>';
    });
    // Draw the selected event above other markers, including simultaneous reviews.
    const focused=selected<0?'':markers.splice(selected,1)[0];
    svg+=markers.join('')+focused;
  }
  const last=quotes.at(-1);
  const rows=events.map((e,i)=>{
    const p=e.At<0?null:quotes.findLast(q=>q[0]<=e.At&&e.At-q[0]<=180);
    const price=e.Price?won(e.Price):p?'직전 '+won(p[1])+' ('+clock(p[0])+')':'';
    const change=e.At>=0&&e.Price>0&&last&&last[0]>e.At
      ? ' · 마지막 시세까지 '+fmtPct((last[1]/e.Price-1)*100) : '';
    return '<button type="button" data-index="'+i+'" aria-pressed="'+(i===selected)+'"'+(simulation(e)?' class="sim"':'')+'>'+
      '<time>'+clock(e.At)+'</time><span><b style="color:'+color(e)+'">'+(simulation(e)?'◆ 개선안 · ':'')+esc(e.Label)+'</b>'+
      price+change+'</span>'+(e.Detail?'<span class="card-sub">'+esc(e.Detail)+'</span>':'')+'</button>';
  }).join('');
  const legend='<div class="plot-legend"><span>━━ 관측가</span><span>● 기존 기록</span>'+
    (comparison?'<label><input type="checkbox" id="chartOverlay"'+(ui.overlay?' checked':'')+'>◆ 개선안 표시</label>':'')+
    (sim?.Stops?.length?'<label><input type="checkbox" id="chartStops"'+(ui.stops?' checked':'')+'><span class="trail-key"></span>모의 매도선</label>':'')+'</div>';
  const html=legend+'<div class="plot-scroll">'+(svg?'<svg width="'+width+'" height="'+(sim?345:320)+
    '" role="img" aria-label="가격과 거래 이벤트">'+svg+'</svg>':'')+'</div>'+
    '<div class="plot-meta card-sub">'+esc(ui.date)+' · KST · '+(last?'마지막 시세 '+clock(last[0])+' '+won(last[1]):'시세 기록 없음')+
    ' · 3분 초과 공백은 연결하지 않음</div>'+
    (rows?'<div class="event-list" role="group" aria-label="시간순 거래 이벤트">'+rows+'</div>':'<div class="empty">기록된 이벤트가 없습니다.</div>');
  return {html,eventKeys,selected,centers:events.map(e=>e.At<0?null:x(e.At))};
}

function renderTimeline(d){
  const select=el('chartSymbol'),body=el('chartBody'),ui=timelineUI;
  const trades=d.dayTrades||[];
  const stocks=new Map(trades.map(t=>[t.symbol,t.name||t.symbol]));
  el('stockChart').hidden=!stocks.size;
  if(!stocks.size)return;
  const previous=select.value;
  const options=Array.from(stocks,([s,n])=>'<option value="'+esc(s)+'">'+esc(n===s?s:n+' · '+s)+'</option>').join('');
  if(select.innerHTML!==options){
    select.innerHTML=options;
    if(stocks.has(previous))select.value=previous;
  }
  select.onchange=()=>renderTimeline(currentData);
  const key=d.selectedDate+select.value;
  const changed=ui.key!==key;
  if(changed){ui.key=key;ui.date=d.selectedDate;ui.tradeID='';ui.event=''}
  const chart=d.timeline?.[select.value]||{}, comparisons=chart.Comparisons||[];
  const chosen=comparisons.find(c=>c.ID===ui.tradeID)||comparisons[0];
  if(chosen)ui.tradeID=chosen.ID;
  const width=Math.max(480,body.clientWidth);
  const plot=timelinePlot(chart,chosen,width,ui);
  const html=comparisonPanel(comparisons,chosen,trades)+plot.html;
  if(html===ui.previousHTML)return;

  const focused=body.contains(document.activeElement)?document.activeElement:null;
  const scrollLeft=changed?0:body.querySelector('.plot-scroll')?.scrollLeft||0;
  const scrollTop=changed?0:body.querySelector('.event-list')?.scrollTop||0;
  body.innerHTML=html;
  ui.previousHTML=html;
  const scroller=body.querySelector('.plot-scroll'),list=body.querySelector('.event-list');
  scroller.scrollLeft=scrollLeft;
  if(list)list.scrollTop=scrollTop;
  if(focused?.id)el(focused.id)?.focus({preventScroll:true});
  else if(focused?.dataset.index!=null)list?.children[plot.selected]?.focus({preventScroll:true});

  body.onchange=ev=>{
    const t=ev.target;
    if(t.id==='chartTrade'){ui.tradeID=t.value;ui.event=''}
    if(t.id==='chartOverlay'){ui.overlay=t.checked;ui.event=''}
    if(t.id==='chartStops')ui.stops=t.checked;
    renderTimeline(currentData);
  };
  body.onclick=ev=>{
    const target=ev.target.closest('[data-index]');
    if(!target)return;
    const i=Number(target.dataset.index);
    ui.event=plot.eventKeys[i];
    renderTimeline(currentData);
    const button=body.querySelector('.event-list').children[i];
    button.focus({preventScroll:true});
    button.scrollIntoView({block:'nearest'});
    if(plot.centers[i]!=null)body.querySelector('.plot-scroll').scrollLeft=plot.centers[i]-body.clientWidth/2;
  };
}

// A hidden tab has zero width during background refresh. Refit it on return.
if(typeof ResizeObserver!=='undefined'){
  let plotWidth=0;
  new ResizeObserver(([entry])=>{
    const w=entry.contentRect.width;
    if(w!==plotWidth){plotWidth=w;if(w)renderTimeline(currentData)}
  }).observe(document.getElementById('chartBody'));
}
