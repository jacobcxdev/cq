const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const source = fs.readFileSync('desktop_submission.js', 'utf8');
const hostId = 'remote-control:env_123abc', threadId = '00000000-0000-7000-8000-000000000001';
const target = {hostId, threadId};
const lost = {
    stage:'outcome-unknown', terminal:true, method:'turn/start', clientUserMessageId:'client',
    diagnostics:{reason:'connection-lost',hostKind:'remote',phase:'response'}, requestId:'rpc'
};
async function run(overrides = {}) {
    let discarded = 0, loaded = 0;
    const idle = {id:threadId, hostId, ephemeral:false, requests:[], hasUnreadTurn:false,
        threadRuntimeStatus:{type:'idle'}, unconfirmedTurnSubmissions:[lost]};
    const manager = {
        getHostId:()=>hostId,
        getConversation:()=>{ return discarded ? {...idle, unconfirmedTurnSubmissions:undefined} : idle; },
        getWorkInProgress:()=>[],
        getNavigationRuntimeState:()=> 'cold',
        getThreadExecutionState:()=>({inProgress:false}),
        isConversationSuppressedAfterArchive:()=>false,
        sendRequest(method,p) {
            assert.equal(p.threadId,threadId);
            if(method==='thread/read') return {thread:{id:threadId,ephemeral:false,path:'/saved',status:{type:'idle'}}};
            if(method==='thread/queue/list') return {data:[],nextCursor:null};
            assert.fail('Unexpected RPC ' + method);
        },
        discardConversationFromCache(id) { assert.equal(id,threadId);discarded++; },
        ensureConversationFirstPage(id) { assert.equal(id,threadId); loaded++; return true; },
        ...overrides
    };
    const services={appServerManagers:{open:id=>{assert.equal(id,hostId);return {status:'ready',manager}}}};
    const ctx = {navigator:{locks:{request:(_k,_o,fn)=>fn({})}},Symbol};
    const rc = await vm.runInNewContext(source,ctx)(async()=>services,{...target});
    return {rc,discarded,loaded};
}
(async()=>{
    assert.deepEqual(await run(),{rc:'refreshed',discarded:1,loaded:1});
    // A history subscription stays hot even after the last turn completes.
    const subscribed = {getNavigationRuntimeState:()=> 'hot'};
    assert.deepEqual(await run(subscribed),{rc:'refreshed',discarded:1,loaded:1});
    const row = (extra={})=>({...lost,...extra});
    const blocked = [
        {getHostId:()=> 'local'},
        {getNavigationRuntimeState:()=> 'unknown'},
        {...subscribed,isConversationSuppressedAfterArchive:()=>true},
        {...subscribed,getThreadExecutionState:()=>({inProgress:true})},
        {getThreadExecutionState:()=>null},
        {getWorkInProgress:()=> [{conversationId:threadId,kind:'pending-send'}]},
        {getWorkInProgress:()=> [{conversationId:null,kind:'queued-follow-up'}]},
        {sendRequest:()=>{throw new Error('disconnected')}},
        ...[{}, {id:'other'}, {ephemeral:true}, {path:null},{status:{type:'active'}}].map(extra=>({
            sendRequest:method=>method==='thread/read'?{thread:Object.keys(extra).length ? {id:threadId,path:'/saved',ephemeral:false,status:{type:'idle'},...extra}:null}:{data:[]}
        })),
        ...[{data:[{}]},{data:[],nextCursor:'next'},{data:null}].map(queue=>({
            sendRequest:method=>method==='thread/read'?{thread:{id:threadId,path:'/saved',ephemeral:false,status:{type:'idle'}}}:queue
        }))
    ];
    const chat = {id:threadId,hostId,ephemeral:false,requests:[],hasUnreadTurn:false,threadRuntimeStatus:{type:'idle'},unconfirmedTurnSubmissions:[lost]};
    // Replies to an unattended handoff mark it unread even when the
    // thread is idle. Preserve the badge across cache reconstruction.
    for (const persisted of [true,false]) {
        let discarded = false, restored = 0;
        const unread = await run({
            getConversation:()=>({...chat, hasUnreadTurn:!discarded || persisted || restored > 0,
                unconfirmedTurnSubmissions:discarded ? [] : [lost]}),
            discardConversationFromCache:id=>{assert.equal(id,threadId); discarded=true;},
            markConversationAsUnread:id=>{assert.equal(id,threadId); restored++;},
        });
        assert.equal(unread.rc,'refreshed');
        assert.equal(restored,persisted ? 0 : 1);
    }
    let reads = 0;
    blocked.push({getConversation:()=>({...chat,hasUnreadTurn:++reads > 1})});
    const badRows=[row({terminal:false}),row({serverQueuedMessageId:'queued'}),row({method:'turn/addUserMessage'}),
        row({method:'thread/inject_items'}),row({clientUserMessageId:null}),row({requestId:null}),
        row({stage:'pending'}),row({diagnostics:{reason:'timeout'}})];
    for(const extra of [{id:'other'},{hostId:'local'},{ephemeral:true},{requests:[{}]},{parentThreadId:'parent'},
        {threadGoal:{status:'active'}},{hasUnreadTurn:null},{threadRuntimeStatus:{type:'active'}},
        ...[[],[lost,lost],...badRows.map(r=>[r])].map(unconfirmedTurnSubmissions=>({unconfirmedTurnSubmissions}))]){
        blocked.push({getConversation:()=>({...chat,...extra})});
    }
    let seen=0;
    blocked.push({getConversation:()=>++seen===1?chat:{...chat,unconfirmedTurnSubmissions:[row({requestId:'later'})]}});
    for (const scenario of blocked) assert.equal((await run(scenario)).discarded,0);
    assert.equal((await run({ensureConversationFirstPage:()=>false})).rc,'reload-failed');
})().catch(err=>{console.error(err);process.exitCode=1});

// Evaluate the same outer script as the native window watcher.
(async()=>{
    const boot = fs.readFileSync(0, 'utf8');
    if (!boot) return;
    let listener, observed=0, checks=0, panel, selected=threadId;
    const fibre = {get memoizedProps(){return {conversationId:selected,hostId}}};
    const editor = {getClientRects:()=>[{}],__reactFiber$fixture:fibre};
    const document = {
        querySelectorAll:s=>s==='[data-codex-composer]'?[editor]:[],
        createElement:()=>({style:{},setAttribute(){},append(...items){this.items=items},remove(){this.removed=true},contains(){return false}}),
        body:{append(el){panel=el;el.isConnected=true}}
    };
    const ctx = vm.createContext({
        navigator:{locks:{request:async(k,o,fn)=>{checks++;return fn(null)}}},
        document,window:{},setTimeout(){}, MutationObserver:class{
        constructor(fn){listener=fn}
        observe(){observed++}
    }});
    for(let i=0;i<2;i++) assert.equal(vm.runInContext(boot,ctx),true);
    assert.equal(observed,1);
    const show = textContent => listener([{addedNodes:[{nodeType:1,closest:()=>({textContent})}]}]);
    show("Another message");
    assert.equal(panel,undefined);
    show("An earlier turn submission is not yet confirmed");
    assert.equal(checks,1);
    assert.equal(panel.items[1].textContent,'Refresh chat');
    await panel.items[1].onclick({isTrusted:false});
    assert.equal(panel.items[1].disabled,undefined);
    selected = "00000000-0000-7000-8000-000000000002";
    await panel.items[1].onclick({isTrusted:true});
    assert.equal(panel.removed,true);
})().catch(err=>{console.error(err);process.exitCode=1});

// Desktop uses the same original-message comparison for the observable
// Send state and in the submission callback, after checking the session.
(async()=>{
    let listener;
    const document = {querySelectorAll:()=>[]};
    const start = vm.runInNewContext(source,{document,window:{},MutationObserver:class{
        constructor(fn){listener=fn}
        observe(){}
    }});
    await start(()=>assert.fail('retry must stay in the editor'),null);
    const fire = (...addedNodes) => listener([{addedNodes}]);
    const turnId='last', originalMessage='Use [$skill](skill://fixture)';
    const base={hostId:'local',conversationId:threadId,turnId,isMostRecentTurn:true,
        mcpTurn:{turnId,status:'failed',items:[]}};
    const open = ({turn={}, latest=turnId, controls={}, message=originalMessage, host='local'}={})=>{
        const sentEdit={hostId:host,threadId,originalMessage:message};
        const submissions=[];
        const draft={historyAtOpen:{latestTurnId:latest},message,document:{},attachments:{files:[{}]}};
        const session={id:'session',content:{get:()=>draft}};
        const bubble={hostId:host,threadId,turnId,onEditMessage:(...args)=>submissions.push(args)};
        let disabled=true;
        const unchanged=()=>sentEdit.originalMessage.trim()===draft.message.trim();
        const editor={sentEdit,initialDraft:{...draft,session},onSubmit:bubble.onEditMessage,
            onDraftChange(next){
                assert.deepEqual({...next},draft);
                assert.equal(next.document,draft.document);
                assert.equal(next.attachments,draft.attachments);
                disabled=controls.pending || controls.viewOnly || controls.blocked || unchanged();
            }};
        const owner={memoizedProps:{...base,hostId:host,...turn}};
        const fibre={memoizedProps:editor,return:{memoizedProps:bubble,return:owner}};
        const button={__reactFiber$fixture:{memoizedProps:{submit(){},submitDisabled:true,...controls},return:fibre}};
        const form={nodeType:1,isConnected:true,
            querySelector:s=>s.includes('submit')?button:null,closest:s=>s==='form.user-message-edit'?form:null};
        fire(form);
        assert.equal(submissions.length,0);
        return {form,owner,sentEdit,submissions,disabled,send(){
            if (!disabled && !unchanged()) editor.onSubmit(draft.message,draft.attachments,latest);
        }};
    };
    const retry=open();
    assert.equal(retry.disabled,false);
    retry.send();
    assert.deepEqual(retry.submissions,[[originalMessage,{files:[{}]},turnId]]);
    retry.form.isConnected=false;
    fire();
    assert.equal(retry.sentEdit.originalMessage,originalMessage);
    assert.equal(Object.getOwnPropertyDescriptor(retry.sentEdit,'originalMessage').writable,true);
    const attachment=open({message:'',host:hostId});
    attachment.send();
    assert.deepEqual(attachment.submissions,[['',{files:[{}]},turnId]]);
    const earlier=open({turn:{isMostRecentTurn:false},latest:'newer'});
    earlier.send();
    assert.deepEqual(earlier.submissions,[[originalMessage,{files:[{}]},'newer']]);
    const stale=open();
    const alternate={};
    stale.owner.return={alternate,stateNode:{current:alternate}};
    stale.owner.alternate={memoizedProps:{...base,isMostRecentTurn:false}};
    stale.send();
    assert.equal(stale.submissions.length,0);
    assert.equal(stale.sentEdit.originalMessage,originalMessage);
    for (const options of [
        {latest:'newer'},{turn:{isMostRecentTurn:false}},{turn:{hostId:'other'}},{turn:{conversationId:'other'}},
        {turn:{turnId:'other'}},{turn:{mcpTurn:{turnId:'other',status:'failed'}}},{turn:{isReadOnly:true}},
        ...['completed','interrupted','inProgress',undefined].map(status=>({turn:{mcpTurn:{turnId,status}}})),
        {controls:{pending:true}},{controls:{cancelDisabled:true}},{controls:{viewOnly:true}},{controls:{blocked:true}}
    ]) assert.equal(open(options).disabled,true);
})().catch(err=>{console.error(err);process.exitCode=1});

// A failed cross-host tool send can have no composer or toast. Reconnect
// while busy, wait for the original turn, and never touch a replacement.
(async()=>{
    for (const scenario of ['normal','reload-disconnected','reload-busy','reload-replaced','opening-error','queue-error']) {
        const replace = scenario==='reload-replaced';
        let connected = false, active = true, changed = false, refreshes = 0;
        let failQueue = scenario==='queue-error';
        const timers = [];
        const manager = {
            getHostId:()=>hostId,
            getConversation:()=>({id:threadId,hostId,ephemeral:false,requests:[],hasUnreadTurn:false,
                threadRuntimeStatus:{type:active?'active':'idle'},
                unconfirmedTurnSubmissions:refreshes ? [] : [{...lost,requestId:changed?'different':'rpc'}]}),
            getWorkInProgress:()=>[],
            getNavigationRuntimeState:()=> 'hot',
            getThreadExecutionState:()=>({inProgress:active}),
            isConversationSuppressedAfterArchive:()=>false,
            sendRequest(method,p){
                assert.equal(p.threadId,threadId);
                if(method==='thread/read') return {thread:{id:threadId,ephemeral:false,path:'/saved',status:{type:'idle'}}};
                if(failQueue){ failQueue=false; throw new Error('connection lost during queue read'); }
                if(method==='thread/queue/list') return {data:[]};
                assert.fail('Unexpected RPC '+method);
            },
            discardConversationFromCache(){assert.equal(active,false);refreshes++},
            ensureConversationFirstPage:()=>true,
        };
        const load=async()=>({appServerManagers:{open:()=>{
            if (!connected && scenario==='opening-error') throw new Error('remote host unavailable');
            return connected ? {status:'ready',manager} : {status:'disconnected'};
        }}});
        const storage=new Map();
        const sessionStorage={getItem:k=>storage.get(k),setItem:(k,v)=>storage.set(k,v),removeItem:k=>storage.delete(k)};
        const renderer=()=>vm.runInNewContext(source,{
            navigator:{locks:{request:(_k,_o,fn)=>fn({})}},Symbol,window:{},sessionStorage,setTimeout:fn=>timers.push(fn),
            document:{querySelectorAll:()=>[]},MutationObserver:class{observe(){}}
        });
        let start=renderer();
        const reload=async()=>{
            await new Promise(setImmediate);
            timers.length=0;
            start=renderer();
            // Only the normal window observer runs. No tool call or toast is replayed.
            await start(load,null);
        };
        await start(load,{...target,automatic:true});
        const tick=async()=>{await new Promise(setImmediate);assert.equal(timers.length,1,scenario);await timers.shift()()};
        if (scenario==='reload-disconnected') await reload();
        connected=true;
        await tick();
        assert.equal(refreshes,0);
        await start(load,{...target,automatic:true});
        active=false;changed=replace;
        if (scenario==='reload-busy' || replace) await reload();
        else await tick();
        if (scenario==='queue-error') await tick();
        await new Promise(setImmediate);
        assert.equal(refreshes,replace?0:1,scenario);
        assert.equal(timers.length,0,scenario);
        assert.equal(storage.size,0,scenario);
    }
})().catch(err=>{console.error(err);process.exitCode=1});
