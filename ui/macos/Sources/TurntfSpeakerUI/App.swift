import AppKit
import Combine
import SwiftUI

@main
struct TurntfSpeakerApp {
    static func main() {
        let app = NSApplication.shared
        let delegate = AppDelegate()
        app.delegate = delegate
        app.setActivationPolicy(.accessory)
        app.run()
    }
}

@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate {
    private let controller = DaemonController()
    private var statusItem: NSStatusItem!
    private var popover: NSPopover!
    private var detailWindow: NSWindow?
    private var cancellables = Set<AnyCancellable>()
    private var quitPending = false

    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        guard !quitPending else { return .terminateLater }
        quitPending = true
        Task { @MainActor in
            do {
                try await controller.stopForQuit()
                sender.reply(toApplicationShouldTerminate: true)
            } catch {
                sender.reply(toApplicationShouldTerminate: false)
                quitPending = false
                controller.errorMessage = "Could not stop daemon: \(error.localizedDescription)"
                openDetailWindow(tab: .status)
            }
        }
        return .terminateLater
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        let menu = NSMenu()
        let appMenu = NSMenu()
        appMenu.addItem(withTitle: "Quit Turntf Speaker", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        let item = NSMenuItem()
        item.submenu = appMenu
        menu.addItem(item)
        NSApplication.shared.mainMenu = menu

        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        if let btn = statusItem.button {
            btn.action = #selector(togglePopover(_:))
            btn.target = self
        }

        popover = NSPopover()
        popover.behavior = .transient
        popover.contentViewController = NSHostingController(
            rootView: PopoverContentView(
                controller: controller,
                onOpenDetailWindow: { [weak self] tab in self?.openDetailWindow(tab: tab) },
                onQuit: { NSApplication.shared.terminate(nil) }
            )
        )

        controller.$snapshot
            .receive(on: RunLoop.main)
            .sink { [weak self] _ in
                self?.updateStatusItemAppearance()
            }
            .store(in: &cancellables)

        updateStatusItemAppearance()
    }

    private func updateStatusItemAppearance() {
        guard let btn = statusItem.button else { return }
        let running = controller.snapshot?.running == true
        let summary = controller.menuBarSummaryText

        let symbolName: String
        if !running {
            symbolName = "speaker.slash"
        } else if summary.hasPrefix("DIRECT") {
            symbolName = "speaker.wave.3.fill"
        } else {
            symbolName = "speaker.wave.2"
        }

        btn.image = NSImage(systemSymbolName: symbolName, accessibilityDescription: "Turntf Speaker")
        btn.title = running && !summary.isEmpty ? " \(summary)" : ""
    }

    @objc private func togglePopover(_ sender: AnyObject?) {
        guard let btn = statusItem.button else { return }
        if popover.isShown {
            popover.performClose(sender)
        } else {
            Task { await controller.refresh() }
            popover.show(relativeTo: btn.bounds, of: btn, preferredEdge: .minY)
            NSApplication.shared.activate(ignoringOtherApps: true)
        }
    }

    private func openDetailWindow(tab: PanelTab = .status) {
        controller.selectedTab = tab
        if tab == .settings {
            Task { await controller.loadConfig() }
        }
        popover.performClose(nil)
        if detailWindow == nil {
            let win = NSWindow(
                contentRect: NSRect(x: 0, y: 0, width: 840, height: 600),
                styleMask: [.titled, .closable, .resizable, .miniaturizable],
                backing: .buffered,
                defer: false
            )
            win.title = "Turntf Speaker"
            win.isReleasedWhenClosed = false
            win.center()
            win.contentViewController = NSHostingController(
                rootView: DetailWindowView(controller: controller)
            )
            detailWindow = win
        }
        detailWindow?.makeKeyAndOrderFront(nil)
        NSApplication.shared.activate(ignoringOtherApps: true)
    }
}
