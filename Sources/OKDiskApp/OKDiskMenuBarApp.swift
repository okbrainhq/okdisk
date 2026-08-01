import AppKit
import SwiftUI

enum OKDiskWindow: String {
    case dashboard = "okdisk.dashboard"

    static let dashboardTitle = "OKDisk Dashboard"
}

/// App delegate responsible for broker shutdown on quit: the app NEVER terminates a gateway under a
/// live mount, so `applicationWillTerminate` requests the broker to unmount every session (unmount
/// FIRST, then gateway teardown) and blocks (bounded) until it has finished. The model is attached
/// from `OKDiskMenuBarApp.init` (the adaptor itself cannot be parameterized).
final class OKDiskAppDelegate: NSObject, NSApplicationDelegate {
    static weak var model: AppModel?

    func applicationWillTerminate(_ notification: Notification) {
        guard let model = Self.model else { return }
        let semaphore = DispatchSemaphore(value: 0)
        Task { @MainActor in
            await model.virtualFolderModel.shutdown()
            semaphore.signal()
        }
        // Bounded wait: unmounts are quick; 20s is far beyond the per-session poll timeout.
        _ = semaphore.wait(timeout: .now() + 20)
    }
}

@main
struct OKDiskMenuBarApp: App {
    @NSApplicationDelegateAdaptor(OKDiskAppDelegate.self) private var appDelegate
    @StateObject private var model = AppModel()

    init() {
        // Attach the model to the delegate so applicationWillTerminate can shut the broker down
        // (unmount all, wait) even though the app object is not otherwise reachable there.
        OKDiskAppDelegate.model = _model.wrappedValue
    }

    var body: some Scene {
        MenuBarExtra {
            OKDiskMenuContent(model: model)
        } label: {
            HStack(spacing: 4) {
                Image(systemName: model.menuStatusIconName)
                if model.hasWarning {
                    Image(systemName: "exclamationmark.triangle.fill")
                }
            }
            .accessibilityLabel("OKDisk \(model.statusLabel)")
            .accessibilityIdentifier(OKDiskAX.menuIcon)
        }
        .menuBarExtraStyle(.menu)

        Window(OKDiskWindow.dashboardTitle, id: OKDiskWindow.dashboard.rawValue) {
            DashboardWindow(model: model)
        }
        .defaultSize(width: 980, height: 680)
    }
}
