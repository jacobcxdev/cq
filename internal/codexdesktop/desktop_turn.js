async (load, {id, turn, started}) => {
    // A cold local renderer knows a remote turn is running but may lack its
    // ID. Native MCP wait_threads checks that ID before inspecting targets.
    let connection, manager;
    try {
        connection = await (await load()).appServerManagers.open('local');
        manager = connection?.manager;
        if (connection?.status !== 'ready' || await manager.getHostId() !== 'local') return false;
        if (await manager.getNavigationRuntimeState(id) !== 'cold') return false;
        const state = await manager.getThreadExecutionState(id);
        if (started ? state?.activeTurnId === turn : state?.activeTurnId !== turn) return false;
        await manager.hydrateBackgroundThreads([id], {includeTurns: true, maxTurns: 1, refreshExisting: true});
        return true;
    } finally {
        manager?.[Symbol.dispose]?.();
        connection?.cloudThreadDeletion?.[Symbol.dispose]?.();
    }
}
