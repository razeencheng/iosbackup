'use strict';
const assert=require('node:assert/strict'),fs=require('node:fs'),path=require('node:path'),vm=require('node:vm');
const listeners={};const nodes=[];let active;
function node(){return {style:{},attrs:{},classList:{add(){},remove(){}},setAttribute(k,v){this.attrs[k]=v},getAttribute(k){return this.attrs[k]},removeAttribute(k){delete this.attrs[k]},contains(n){return n===this},getBoundingClientRect(){return {left:375,right:390,top:100,bottom:130,width:320,height:100}},closest(selector){return (selector==='[data-term]'&&this.attrs['data-term']||selector==='[data-hint]'&&this.attrs['data-hint'])?this:null},focus(){active=this},remove(){this.removed=true}}}
const doc={body:{appendChild(n){nodes.push(n)}},createElement:node,addEventListener(k,f){listeners[k]=f},get activeElement(){return active}};
const winListeners={};const window={document:doc,innerWidth:390,innerHeight:667,addEventListener(k,f){winListeners[k]=f},setTimeout,clearTimeout,IOSBKI18n:{t(k){return k}}};
vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/term-hints.js'),'utf8'),{window});
const b=node();b.setAttribute('data-term','pinned');active=b;listeners.focusin({target:b});assert.ok(b.attrs['aria-describedby']);assert.equal(nodes.at(-1).attrs.role,'tooltip');assert.ok(parseFloat(nodes.at(-1).style.left)<=62,'keep tooltip inside narrow viewport');
listeners.click({target:b,stopPropagation(){}});listeners.keydown({key:'Escape'});assert.equal(b.attrs['aria-describedby'],undefined,'Escape clears relationship');
listeners.click({target:b,stopPropagation(){}});assert.ok(b.attrs['aria-describedby'],'touch/click opens');listeners.click({target:node(),stopPropagation(){}});assert.equal(b.attrs['aria-describedby'],undefined);
console.log('term hints support focus, click, Escape, outside dismissal and viewport boundaries');

const check=node();check.setAttribute('data-hint','Backup file check · Check passed\n2026-11-03');listeners.focusin({target:check});assert.equal(nodes.at(-1).textContent,check.attrs['data-hint'],'dynamic check evidence uses the same accessible tooltip');listeners.keydown({key:'Escape'});

// 回归验证：菜单收起显式关闭、锚点隐藏自动收起、Escape 阻止向菜单穿透、首屏语言同步。
{
  const docListeners={};
  const winEvt={};
  const popups=[];
  let visible=true;
  const termBtn=node();
  termBtn.setAttribute('data-term','deployment_tz');
  termBtn.setAttribute('aria-label','Explain Deployment time zone');
  termBtn.isConnected=true;
  termBtn.getClientRects=()=>visible?[{left:10,top:10,width:18,height:18}]:[];
  const d={
    readyState:'loading',
    body:{appendChild(n){popups.push(n);}},
    createElement:node,
    querySelectorAll(sel){return sel==='[data-term]'?[termBtn]:[];},
    addEventListener(k,f){(docListeners[k]=docListeners[k]||[]).push(f);}
  };
  const w={
    document:d,innerWidth:390,innerHeight:667,setTimeout,clearTimeout,
    addEventListener(k,f){(winEvt[k]=winEvt[k]||[]).push(f);},
    IOSBKI18n:{t(k,p){return k==='term.deployment_tz.title'?'部署时区':(k==='history.explain'?'了解'+p.term:k);}}
  };
  vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/term-hints.js'),'utf8'),{window:w});
  // 首屏 DOMContentLoaded 时按当前客户端语言同步 aria-label。
  docListeners.DOMContentLoaded.forEach(fn=>fn());
  assert.equal(termBtn.getAttribute('aria-label'),'了解部署时区','DOMContentLoaded syncs term aria-label to active locale');

  // 固定打开后，第一次 Escape 仅关闭浮层且阻止同节点上的菜单监听。
  let menuEscapeTriggered=false;
  docListeners.keydown.push(e=>{if(e.key==='Escape'&&!e.defaultPrevented)menuEscapeTriggered=true;});
  docListeners.click.forEach(fn=>fn({target:termBtn,stopPropagation(){}}));
  assert.equal(w.IOSBKTermHints.isOpen(),true);
  let immediateStopped=false;
  const escEvt={key:'Escape',defaultPrevented:false,preventDefault(){this.defaultPrevented=true;},stopImmediatePropagation(){immediateStopped=true;}};
  for(const fn of docListeners.keydown){fn(escEvt);if(immediateStopped)break;}
  assert.equal(w.IOSBKTermHints.isOpen(),false,'first Escape closes pinned tooltip');
  assert.equal(immediateStopped,true,'Escape stops immediate propagation so menu stays open');
  assert.equal(menuEscapeTriggered,false,'menu listener does not close menu on tooltip Escape');

  // 再次固定打开后，模拟菜单隐藏导致锚点不可见 -> scroll/resize 触发自动清理。
  docListeners.click.forEach(fn=>fn({target:termBtn,stopPropagation(){}}));
  assert.ok(termBtn.getAttribute('aria-describedby'));
  visible=false;
  winEvt.scroll.forEach(fn=>fn());
  assert.equal(termBtn.getAttribute('aria-describedby'),undefined,'hidden anchor closes tooltip on scroll');
  assert.equal(w.IOSBKTermHints.isOpen(),false);

  // 再次打开后通过显式接口 close() 清理。
  visible=true;
  docListeners.click.forEach(fn=>fn({target:termBtn,stopPropagation(){}}));
  assert.equal(w.IOSBKTermHints.isOpen(),true);
  w.IOSBKTermHints.close();
  assert.equal(w.IOSBKTermHints.isOpen(),false,'explicit close removes pinned tooltip when menu closes');
  assert.equal(termBtn.getAttribute('aria-describedby'),undefined);
  console.log('term hints handle menu close, hidden anchor, layered Escape and initial locale label sync');
}
