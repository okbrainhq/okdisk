import Foundation

/// In-process scheduler that automatically backs up folders whose `BackupSchedule` is due.
///
/// The app process hosts the engine (design §3.2), so scheduled backups run here rather than via a
/// launchd helper. The scheduler is a thin client of `OKDiskServiceProtocol`: on every tick it reads
/// each folder's schedule plus its last completed backup time, and for every folder that is due it
/// enqueues a normal backup through the same `OperationCoordinator` the GUI and CLI use. This means
/// scheduled backups are serialized with manual operations and respect conflict/replica preflight.
///
/// Scheduling decisions are pure and live on `BackupSchedule.isDue(now:lastBackup:calendar:)`; this
/// type only drives them on a timer. The clock and calendar are injectable so tests can evaluate
/// schedules deterministically and drive `tick()` directly without waiting for the wall-clock loop.
///
/// It is a lock-guarded reference type (like `ProgressReporter`) rather than an actor so `start()`
/// and `stop()` stay synchronous for the `EngineHost`; the only mutable state is the loop task.
public final class BackupScheduler: @unchecked Sendable {
    private let service: OKDiskServiceProtocol
    private let tickInterval: TimeInterval
    private let calendar: Calendar
    private let clock: @Sendable () -> Date
    private let logStore: ScheduleLogStore?
    private let lock = NSLock()
    private var loopTask: Task<Void, Never>?

    public init(
        service: OKDiskServiceProtocol,
        tickInterval: TimeInterval = 30,
        calendar: Calendar = .current,
        clock: @escaping @Sendable () -> Date = { Date() },
        logStore: ScheduleLogStore? = nil
    ) {
        self.service = service
        self.tickInterval = tickInterval
        self.calendar = calendar
        self.clock = clock
        self.logStore = logStore
    }

    /// Starts the background tick loop. Idempotent — calling it again while running does nothing.
    public func start() {
        lock.lock()
        guard loopTask == nil else {
            lock.unlock()
            return
        }
        let interval = tickInterval
        loopTask = Task { [weak self] in
            while !Task.isCancelled {
                guard let scheduler = self else { return }
                await scheduler.tick()
                try? await Task.sleep(nanoseconds: UInt64(interval * 1_000_000_000))
            }
        }
        lock.unlock()
    }

    /// Stops the background tick loop.
    public func stop() {
        lock.lock()
        let task = loopTask
        loopTask = nil
        lock.unlock()
        task?.cancel()
    }

    /// Evaluates every folder's schedule once and triggers a backup for each folder that is due.
    ///
    /// If another operation is already running, the tick yields entirely (the folder stays due and is
    /// retried next tick). Per-folder backup errors — `operationBusy`, `conflictsBlocked`, an offline
    /// destination, etc. — are swallowed so one problematic folder never blocks the others; the
    /// folder simply remains due and is retried on the next tick.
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
