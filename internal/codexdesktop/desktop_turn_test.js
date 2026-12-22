const assert = require('node:assert/strict');
const fs = require('node:fs');
const refresh = require('node:vm').runInThisContext('(' + fs.readFileSync('desktop_turn.js', 'utf8') + ')');

async function test() {
    const id = 'caller', turn = 'remote-turn';
    let activeTurnId = null, latest = turn, reads = 0, disposed = 0;
    const manager = {
        getHostId: () => 'local',
        getNavigationRuntimeState: () => 'cold',
        getThreadExecutionState: () => ({inProgress: !!latest, activeTurnId}),
        hydrateBackgroundThreads(ids, options) {
            assert.deepEqual(ids, [id]);
            assert.deepEqual(options, {includeTurns: true, maxTurns: 1, refreshExisting: true});
            activeTurnId = latest;
            reads++;
        },
        [Symbol.dispose]() { disposed++; },
    };
    const load = () => ({appServerManagers: {open(host) {
        assert.equal(host, 'local');
        return {manager, status: 'ready'};
    }}});
    const sync = started => refresh(load, {id, turn, started});
    assert.equal(await sync(true), true);
    assert.equal(activeTurnId, turn);
    assert.equal(await sync(true), false);
    latest = null;
    assert.equal(await sync(false), true);
    assert.equal(activeTurnId, null);
    activeTurnId = 'newer';
    assert.equal(await sync(false), false);
    manager.getNavigationRuntimeState = () => 'loaded';
    assert.equal(await sync(true), false);
    manager.getNavigationRuntimeState = () => 'cold';
    manager.getHostId = () => 'remote';
    assert.equal(await sync(true), false);
    assert.equal(reads, 2);
    assert.equal(disposed, 6);
}
test().catch(error => { console.error(error); process.exitCode = 1; });
