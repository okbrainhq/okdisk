import Foundation
import OKDiskCore

// MARK: - M5 T5.2 Mount doctor rendering
//
// Human-readable rendering of `VirtualFolderBrokerDoctorReport` (JSON mode emits the report itself).

struct MountDoctorRenderer {
    static func render(_ report: VirtualFolderBrokerDoctorReport, printer: Printer) {
        printer.line("Mount Doctor")
        printer.line("  broker:        \(report.brokerAlive ? "alive" : "dead") (pid \(report.brokerPID ?? 0), socket \(report.socketPath ?? "-"))")
        printer.line("  mount helper:  \(report.helperPresent ? "/sbin/mount_webdav present" : "/sbin/mount_webdav MISSING")")
        printer.line("  macOS:         \(report.osVersion)")
        printer.line("  GUI session:   \(report.guiSessionActive ? "active (interactive /Volumes fallback available)" : "none (headless — /Volumes fallback may prompt or fail)")")

        if let path = report.path {
            printer.line("  path \(path.path):")
            printer.line("    exists: \(path.exists)   directory: \(path.isDirectory)   user-owned: \(path.isUserOwned)   empty: \(path.isEmpty)")
            if path.directPathCaveat {
                printer.line("    caveat: this macOS (26.4+) may deny or prompt for a direct custom mount path — use --actual-path volumes")
            }
        }

        if let server = report.server {
            let serverID = server.serverID.map { " (server \($0))" } ?? ""
            let detail = server.detail.map { " — \($0)" } ?? ""
            printer.line("  server \(server.host):\(server.port): \(server.status)\(serverID)\(detail)")
        }

        if !report.mounts.isEmpty {
            printer.line("  mounts:")
            for mount in report.mounts {
                let remote = mount.remoteHost.map { "  [\($0):\(mount.remotePort ?? 0)]" } ?? ""
                printer.line("    \(mount.name) [\(mount.state)] requested \(mount.requestedPath) -> actual \(mount.actualMountPath)\(remote)")
            }
        } else {
            printer.line("  mounts: (none)")
        }

        if !report.staleMounts.isEmpty {
            printer.line("  STALE mounts (dead gateway, live filesystem — run 'unmount --force'):")
            for mount in report.staleMounts {
                printer.line("    \(mount.name) at \(mount.actualMountPath)")
            }
        } else {
            printer.line("  stale mounts: (none)")
        }

        printer.jsonObject(report)
    }
}
