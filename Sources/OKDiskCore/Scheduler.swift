import Foundation

/// In-process scheduler that automatically backs up folders whose `BackupSchedule` is due.
///
/// The app process hosts the engine (design §3.2), so scheduled backups run here rather than via a
/// launchd helper. The scheduler is a thin client of `OKDiskServiceProtocol`: it reads each folder's
/// schedule plus its last completed backup time, and for every folder that is due it enqueues a normal
/// backup through the same `OperationCoordinator` the GUI and CLI use. This means scheduled backups are
/// serialized with manual operations and respect conflict/replica preflight.
///
/// Scheduling decisions are pure and live on `BackupSchedule.isDue(now:lastBackup:calendar:)`; this
/// type only drives them. The clock and calendar are injectable so tests can evaluate schedules
/// deterministically and drive `tick()` directly without waiting for the wall-clock loop.
///
/// ## Idle behaviour (time-driven loop)
///
/// Reading a folder's schedule info requires `Engine.loadState()`, which replays every connected
/// destination's metadata log — cheap for a tiny store but CPU-heavy once destinations hold large
/// logs. Doing that on a fixed 30s tick keeps the CPU busy even when no backup is due for hours.
///
/// To keep idle CPU near zero, the background loop is **time-driven** rather than fixed-interval:
/// it caches the schedule info, works out the earliest time any enabled folder could next become due
/// (`BackupSchedule.upcomingFireDate`), and sleeps until then — capped by a slow `refreshInterval`
/// so schedule edits made elsewhere (GUI/CLI) are still picked up within a few minutes. It only calls
/// back into the engine when a folder is actually due (or to refresh the cache on the slow cadence).
/// Until a backup is due, the loop does nothing but compare the clock against the cached fire times.
///
/// `tick()` retains the original "evaluate everything once, right now" semantics (and is what the
/// tests drive); the wall-clock loop uses the time-driven `runCycle()` instead.
///
/// It is a lock-guarded reference type (like `ProgressReporter`) rather than an actor so `start()`
/// and `stop()` stay synchronous for the `EngineHost`; the only mutable state is the loop task plus a
/// small schedule cache that is touched exclusively by the serial loop task.
public final class BackupScheduler: @unchecked Sendable {
    private let service: OKDiskServiceProtocol
    private let tickInterval: TimeInterval
    private let refreshInterval: TimeInterval
    private let calendar: Calendar
    private let clock: @Sendable () -> Date
    private let logStore: ScheduleLogStore?
    private let lock = NSLock()
    private var loopTask: Task<Void, Never>?

    // Schedule cache. Accessed only from the serial loop task (`runCycle`), so it needs no lock of
    // its own; `tick()` deliberately bypasses the cache and reads fresh state every call.
    private var cachedInfos: [FolderScheduleInfo]?
    private var lastRefreshAt: Date = .distantPast

    /// Lower bound on the idle sleep so a fire time that lands on "now" (or a rounding slip) can
    /// never turn the loop into a busy spin.
    private static let minimumIdleDelay: TimeInterval = 1

    public init(
        service: OKDiskServiceProtocol,
        tickInterval: TimeInterval = 30,
        refreshInterval: TimeInterval = 300,
        calendar: Calendar = .current,
        clock: @escaping @Sendable () -> Date = { Date() },
        logStore: ScheduleLogStore? = nil
    ) {
        self.service = service
        self.tickInterval = tickInterval
        self.refreshInterval = refreshInterval
        self.calendar = calendar
        self.clock = clock
        self.logStore = logStore
    }

    /// Starts the background time-driven loop. Idempotent — calling it again while running does nothing.
    public func start() {
        lock.lock()
        guard loopTask == nil else {
            lock.unlock()
            return
        }
        loopTask = Task { [weak self] in
            while !Task.isCancelled {
                guard let scheduler = self else { return }
                let delay = await scheduler.runCycle()
                if Task.isCancelled { return }
                try? await Task.sleep(nanoseconds: delay)
            }
        }
        lock.unlock()
    }

    /// Stops the background loop.
    public func stop() {
        lock.lock()
        let task = loopTask
        loopTask = nil
        lock.unlock()
        task?.cancel()
    }

    /// Evaluates every folder's schedule once and triggers a backup for each folder that is due.
    ///
    /// This is the original fixed-tick behaviour, kept intact for tests and for callers that want an
    /// immediate, unconditional evaluation. It always reads fresh state (no cache). The wall-clock
    /// loop does not call this; it uses `runCycle()`, which sleeps until something is actually due.
    ///
    /// If another operation is already running, the tick yields entirely (the folder stays due and is
    /// retried next tick). Per-folder backup errors — `operationBusy`, `conflictsBlocked`, an offline
    /// destination, etc. — are swallowed so one problematic folder never blocks the others; the
    /// folder simply remains due and is retried later.
    public func tick() async {
        // Yield to any in-flight operation (manual or scheduled) instead of competing for the slot.
        let status = await service.getStatus()
        guard status.activeOperationID == nil else { return }

        let infos: [FolderScheduleInfo]
        do {
            infos = try await service.getFolderScheduleInfo()
        } catch {
            return
        }

        let now = clock()
        for info in infos where info.schedule.isEnabled {
            let lastBackup = info.lastBackupAtUTC.flatMap(okdiskParseUTC)
            guard info.schedule.isDue(now: now, lastBackup: lastBackup, calendar: calendar) else { continue }
            await runScheduledBackup(for: info)
        }
    }

    /// One iteration of the time-driven loop. Returns how many nanoseconds the loop should sleep
    /// before the next meaningful check.
    ///
    /// - Refreshes the cached schedule info only when it is missing or older than `refreshInterval`
    ///   (this is the only engine call made while idle, and it happens at most once per
    ///   `refreshInterval`).
    /// - If any enabled folder is due, yields to an in-flight operation and otherwise fires the due
    ///   backups, then returns the short `tickInterval` so the freshly updated last-backup times are
    ///   re-read promptly and the folder can go back to sleep.
    /// - If nothing is due, returns the time until the earliest next fire date, capped by
    ///   `refreshInterval` — so an idle process with, say, a daily schedule sleeps for hours and does
    ///   no work until the backup is actually due.
    ///
    /// Exposed (rather than private) so tests can drive the time-driven orchestration directly.
    public func runCycle() async -> UInt64 {
        let now = clock()

        let needsRefresh = cachedInfos == nil || now.timeIntervalSince(lastRefreshAt) >= refreshInterval
        if needsRefresh {
            if let fresh = try? await service.getFolderScheduleInfo() {
                cachedInfos = fresh
                lastRefreshAt = now
            }
        }

        guard let infos = cachedInfos else {
            // Could not read schedule info (e.g. destinations briefly unavailable). Fall back to the
            // legacy fixed cadence and try again soon.
            return Self.nanoseconds(tickInterval)
        }

        let dueInfos = infos.filter { info in
            guard info.schedule.isEnabled else { return false }
            let lastBackup = info.lastBackupAtUTC.flatMap(okdiskParseUTC)
            return info.schedule.isDue(now: now, lastBackup: lastBackup, calendar: calendar)
        }

        if !dueInfos.isEmpty {
            // Yield to any in-flight operation (manual or scheduled) instead of competing for the slot.
            let status = await service.getStatus()
            if status.activeOperationID == nil {
                for info in dueInfos {
                    await runScheduledBackup(for: info)
                }
                // A backup ran, so its last-backup time changed. Force a cache refresh on the next
                // cycle; otherwise the stale cache would still show the folder as due and re-fire it.
                lastRefreshAt = .distantPast
            }
            // Either we fired backups (and need fresh state) or we were busy (and must retry soon):
            // re-check on the short cadence rather than sleeping until the next scheduled fire time.
            return Self.nanoseconds(tickInterval)
        }

        // Nothing is due: sleep until the earliest next fire time, capped so schedule edits made
        // elsewhere are still picked up within `refreshInterval`.
        return Self.nanoseconds(idleDelay(now: now, infos: infos))
    }

    /// How long to sleep when no folder is currently due: the time until the earliest enabled
    /// folder's next fire date, capped at `refreshInterval` (and never below `minimumIdleDelay`).
    ///
    /// Pure and side-effect free so it can be unit-tested directly. Folders with a disabled schedule
    /// are ignored; if no enabled folder has a computable fire date the full `refreshInterval` is
    /// returned, so an idle process simply sleeps.
    public func idleDelay(now: Date, infos: [FolderScheduleInfo]) -> TimeInterval {
        let refreshDeadline = now.addingTimeInterval(refreshInterval)
        let nextFire = infos
            .filter { $0.schedule.isEnabled }
            .compactMap { info -> Date? in
                let lastBackup = info.lastBackupAtUTC.flatMap(okdiskParseUTC)
                return info.schedule.upcomingFireDate(now: now, lastBackup: lastBackup, calendar: calendar)
            }
            .min()
        let wakeDate = min(nextFire ?? refreshDeadline, refreshDeadline)
        return max(wakeDate.timeIntervalSince(now), Self.minimumIdleDelay)
    }

    private static func nanoseconds(_ seconds: TimeInterval) -> UInt64 {
        UInt64(max(seconds, 0) * 1_000_000_000)
    }

    /// Runs one scheduled backup for a due folder and records the outcome in the local schedule log.
    ///
    /// `startBackup` blocks until the operation completes (it awaits the coordinator), so by the time
    /// it returns the backup is finished and its summary is available via `getOperation`. Errors are
    /// classified: `operationBusy`/`conflictsBlocked` are logged as `.skipped` (the folder stays due
    /// and is retried next tick); anything else is `.failed`. The folder always remains due until a
    /// backup actually completes, so a logged failure/skip is automatically retried.
    private func runScheduledBackup(for info: FolderScheduleInfo) async {
        let triggeredAt = okdiskNowUTC()
        do {
            let operationID = try await service.startBackup(folderID: info.folderID)
            let finishedAt = okdiskNowUTC()
            var filesMirrored = 0
            var bytesMirrored: Int64 = 0
            var message: String? = "Scheduled backup completed"
            if let operation = await service.getOperation(operationID), let summary = operation.summary {
                filesMirrored = summary.filesMirrored
                bytesMirrored = summary.bytesMirrored
                if let summaryMessage = summary.message { message = summaryMessage }
            }
            await logStore?.record(ScheduleLogEntry(
                folderID: info.folderID,
                sourcePath: info.sourcePath,
                scheduleDescription: info.schedule.humanDescription,
                triggeredAtUTC: triggeredAt,
                finishedAtUTC: finishedAt,
                status: .succeeded,
                operationID: operationID,
                filesMirrored: filesMirrored,
                bytesMirrored: bytesMirrored,
                message: message
            ))
        } catch {
            let finishedAt = okdiskNowUTC()
            let status: ScheduleLogEntry.Status
            switch error {
            case OKDiskError.operationBusy, OKDiskError.conflictsBlocked:
                status = .skipped
            default:
                status = .failed
            }
            await logStore?.record(ScheduleLogEntry(
                folderID: info.folderID,
                sourcePath: info.sourcePath,
                scheduleDescription: info.schedule.humanDescription,
                triggeredAtUTC: triggeredAt,
                finishedAtUTC: finishedAt,
                status: status,
                operationID: nil,
                filesMirrored: 0,
                bytesMirrored: 0,
                message: error.localizedDescription
            ))
            // Busy, conflicts, offline destination, insufficient replicas, etc. The folder remains
            // due and is retried on the next tick.
        }
    }
}
