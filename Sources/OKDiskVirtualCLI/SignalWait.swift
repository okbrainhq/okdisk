import Dispatch
import Foundation

/// Suspends an async task until SIGINT or SIGTERM arrives, then resumes it exactly once so a
/// long-running command (the LAN `serve` daemon) can shut down cleanly. The default signal
/// disposition is ignored so the process is not killed before the handler runs; the DispatchSource
/// signal sources deliver the signal to a queue instead.
final class SignalWatcher {
    private let lock = NSLock()
    private var continuation: CheckedContinuation<Void, Never>?
    private var sources: [DispatchSourceSignal] = []

    /// Suspends until a termination signal is received.
    func wait() async {
        await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
            lock.lock()
            self.continuation = continuation
            lock.unlock()
            install()
        }
    }

    private func install() {
        for sig in [SIGINT, SIGTERM] {
            signal(sig, SIG_IGN)
            let source = DispatchSource.makeSignalSource(signal: sig, queue: .global())
            source.setEventHandler { [weak self] in self?.fire() }
            source.resume()
            lock.lock()
            sources.append(source)
            lock.unlock()
        }
    }

    private func fire() {
        lock.lock()
        let continuation = self.continuation
        self.continuation = nil
        let sources = self.sources
        self.sources = []
        lock.unlock()
        sources.forEach { $0.cancel() }
        continuation?.resume()
    }
}
