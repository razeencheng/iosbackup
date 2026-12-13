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

// 回归验证：加载真实 index.html 齿轮菜单脚本与 term-hints.js 的完整多监听事件链。
{
  const indexTemplate=fs.readFileSync(path.join(__dirname,'../templates/index.html'),'utf8');
  const menuSnippet=indexTemplate.slice(indexTemplate.indexOf('/* ============== top-bar 菜单'),indexTemplate.indexOf('/* ============== backup settings'));
  const docListeners={};
  const winEvt={};
  const popups=[];
  let focused=null;
  let tzRect={left:260,right:278,top:100,bottom:118,width:18,height:18};
  let tzVisible=true;
  function makeEl(id){
    const classes=new Set();
    const el={
      id,style:{},attrs:{},children:[],isConnected:true,
      classList:{
        add(c){classes.add(c);},
        remove(c){classes.delete(c);},
        contains(c){return classes.has(c);},
        toggle(c){if(classes.has(c)){classes.delete(c);return false;}classes.add(c);return true;}
      },
      setAttribute(k,v){this.attrs[k]=String(v);},
      getAttribute(k){return this.attrs[k];},
      removeAttribute(k){delete this.attrs[k];},
      appendChild(child){this.children.push(child);},
      contains(target){return target===this||this.children.some(c=>c.contains&&c.contains(target));},
      getBoundingClientRect(){return this===tzBtn?tzRect:{left:20,right:38,top:200,bottom:218,width:18,height:18};},
      getClientRects(){if(this===tzBtn)return (tzVisible&&!menuDropdown.classList.contains('hidden'))?[tzRect]:[];return [{left:20,top:200,width:18,height:18}];},
      closest(sel){return (sel==='[data-term]'&&this.attrs['data-term']||sel==='[data-hint]'&&this.attrs['data-hint'])?this:null;},
      focus(){focused=this;},
      remove(){this.removed=true;}
    };
    return el;
  }
  const menuBtn=makeEl('menuBtn');
  const menuDropdown=makeEl('menuDropdown');menuDropdown.classList.add('hidden');
  const tzBtn=makeEl('tzHint');tzBtn.setAttribute('data-term','deployment_tz');tzBtn.setAttribute('aria-label','Explain Deployment time zone');
  menuDropdown.appendChild(tzBtn);
  const outsideTerm=makeEl('logicalSizeHint');outsideTerm.setAttribute('data-term','logical_size');
  const d={
    readyState:'loading',
    body:{appendChild(n){popups.push(n);}},
    createElement:()=>makeEl('popup'),
    getElementById(id){return ({menuBtn,menuDropdown})[id]||null;},
    querySelector(){return null;},
    querySelectorAll(sel){return sel==='[data-term]'?[tzBtn,outsideTerm]:[];},
    addEventListener(k,f){(docListeners[k]=docListeners[k]||[]).push(f);}
  };
  const ctx={
    document:d,innerWidth:390,innerHeight:667,setTimeout,clearTimeout,modalOpen:false,
    addEventListener(k,f){(winEvt[k]=winEvt[k]||[]).push(f);},
    IOSBKI18n:{t(k,p){return k==='term.deployment_tz.title'?'部署时区':(k==='history.explain'?'了解'+p.term:k);}}
  };
  ctx.window=ctx;
  vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/term-hints.js'),'utf8'),ctx);
  vm.runInNewContext(menuSnippet,ctx);

  function fireDoc(type,evt){
    let stopped=false;
    evt.defaultPrevented=false;
    evt.preventDefault=()=>{evt.defaultPrevented=true;};
    evt.stopPropagation=()=>{};
    evt.stopImmediatePropagation=()=>{stopped=true;};
    for(const fn of (docListeners[type]||[])){fn(evt);if(stopped)break;}
  }

  // 1. 首屏 DOMContentLoaded 按客户端语言同步 aria-label。
  docListeners.DOMContentLoaded.forEach(fn=>fn());
  assert.equal(tzBtn.getAttribute('aria-label'),'了解部署时区','DOMContentLoaded syncs term aria-label');

  // 2. 打开菜单 → 固定时区提示 → 点击浮层正文不关菜单 → 再点齿轮收起时清理浮层。
  ctx.toggleMenu();
  assert.equal(menuDropdown.classList.contains('hidden'),false);
  fireDoc('click',{target:tzBtn});
  assert.equal(ctx.IOSBKTermHints.isOpen(),true);
  fireDoc('click',{target:popups.at(-1)});
  assert.equal(menuDropdown.classList.contains('hidden'),false,'clicking tooltip text keeps menu open');
  assert.equal(ctx.IOSBKTermHints.isOpen(),true);
  ctx.toggleMenu();
  fireDoc('click',{target:menuBtn});
  assert.equal(menuDropdown.classList.contains('hidden'),true);
  assert.equal(ctx.IOSBKTermHints.isOpen(),false,'closing menu removes pinned timezone tooltip');
  assert.equal(tzBtn.getAttribute('aria-describedby'),undefined);

  // 3. 打开菜单 → 直接点菜单外的其他术语问号 → 菜单关闭但新打开的外部浮层不得被误删。
  ctx.toggleMenu();
  fireDoc('click',{target:outsideTerm});
  assert.equal(menuDropdown.classList.contains('hidden'),true,'clicking outside term closes menu');
  assert.equal(ctx.IOSBKTermHints.isOpen(),true,'outside term tooltip stays open on first click');
  assert.ok(outsideTerm.getAttribute('aria-describedby'));
  ctx.IOSBKTermHints.close();

  // 4. 打开菜单 → 固定时区提示 → 第 1 次 Escape 仅关浮层 → 第 2 次 Escape 关菜单并归还焦点给齿轮。
  ctx.toggleMenu();
  fireDoc('click',{target:tzBtn});
  focused=tzBtn;
  fireDoc('keydown',{key:'Escape'});
  assert.equal(ctx.IOSBKTermHints.isOpen(),false,'first Escape closes pinned tooltip');
  assert.equal(menuDropdown.classList.contains('hidden'),false,'first Escape keeps menu open');
  fireDoc('keydown',{key:'Escape'});
  assert.equal(menuDropdown.classList.contains('hidden'),true,'second Escape closes menu');
  assert.equal(focused,menuBtn,'second Escape returns focus to menuBtn');

  // 5. 锚点滚出视口后自动关闭浮层。
  ctx.toggleMenu();
  fireDoc('click',{target:tzBtn});
  tzRect={left:260,right:278,top:-150,bottom:-132,width:18,height:18};
  winEvt.scroll.forEach(fn=>fn());
  assert.equal(ctx.IOSBKTermHints.isOpen(),false,'scrolled-off-viewport anchor closes tooltip');
  console.log('term hints + real menu listeners handle scoped close, outside terms, tooltip click, layered Escape and scroll');
}
