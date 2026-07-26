import Foundation

@objc(OKDiskXPCStatusProtocol)
public protocol OKDiskXPCStatusProtocol {
    func getStatusJSON(reply: @escaping (NSString) -> Void)
}

public final class EngineHost {
    public let service: OKDiskService
    /// Local-only scheduled-backup history log. Lives beside the destinations config; it is never
    /// read by core replay/conflict logic, so its corruption or deletion cannot affect backups.
    public let scheduleLog: ScheduleLogStore
    private var xpcListener: OKDiskXPCListener?
    private var scheduler: BackupScheduler?

    public init(configPath: String? = nil, hostname: String = okdiskCurrentHostname(), environment: OKDiskEnvironment = .development) {
        self.service = OKDiskService(configPath: configPath, hostname: hostname, environment: environment)
        self.scheduleLog = ScheduleLogStore(dbPath: ScheduleLogStore.defaultDBPath(configPath: configPath, environment: environment))
    }

    public func startXPCListener(name: String = OKDiskXPCListener.defaultServiceName) {
        guard xpcListener == nil else { return }
        let listener = OKDiskXPCListener(service: service, serviceName: name)
        listener.resume()
        xpcListener = listener
    }

    public func stopXPCListener() {
        xpcListener?.invalidate()
        xpcListener = nil
    }

    /// Starts the in-process scheduled-backup loop. Idempotent. The scheduler is time-driven: it
    /// sleeps until the earliest folder is due (capped by `refreshInterval`) rather than polling on a
    /// fixed tick, so an idle process does no work until a backup is actually due. Due backups are
    /// enqueued through the same service the GUI uses, recording each attempt in the local
    /// `scheduleLog`. `tickInterval` is the short re-check cadence used only while something is due.
    public func startScheduler(tickInterval: TimeInterval = 30, refreshInterval: TimeInterval = 300) {
        guard scheduler == nil else { return }
        let scheduler = BackupScheduler(service: service, tickInterval: tickInterval, refreshInterval: refreshInterval, logStore: scheduleLog)
        scheduler.start()
        self.scheduler = scheduler
    }

    public func stopScheduler() {
        scheduler?.stop()
        scheduler = nil
    }
}

public final class OKDiskXPCListener: NSObject, NSXPCListenerDelegate {
    public static let defaultServiceName = "com.okdisk.service.xpc"

    private let listener: NSXPCListener
    private let exportedObject: OKDiskXPCExportedObject

    public init(service: OKDiskService, serviceName: String = OKDiskXPCListener.defaultServiceName) {
        self.listener = NSXPCListener(machServiceName: serviceName)
        self.exportedObject = OKDiskXPCExportedObject(service: service)
        super.init()
        listener.delegate = self
    }

    public func resume() {
        listener.resume()
    }

    public func invalidate() {
        listener.invalidate()
    }

    public func listener(_ listener: NSXPCListener, shouldAcceptNewConnection newConnection: NSXPCConnection) -> Bool {
        newConnection.exportedInterface = NSXPCInterface(with: OKDiskXPCStatusProtocol.self)
        newConnection.exportedObject = exportedObject
        newConnection.resume()
        return true
    }
}

public final class OKDiskXPCExportedObject: NSObject, OKDiskXPCStatusProtocol {
    private let service: OKDiskService

    init(service: OKDiskService) {
        self.service = service
    }

    public func getStatusJSON(reply: @escaping (NSString) -> Void) {
        Task {
            let status = await service.getStatus()
            let data = (try? okdiskJSONEncoder(pretty: true).encode(status)) ?? Data("{}".utf8)
            reply(String(decoding: data, as: UTF8.self) as NSString)
        }
    }
}
