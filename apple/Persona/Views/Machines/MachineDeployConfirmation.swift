import SwiftUI

extension View {
    /// What Redeploy asks before it replaces a build that is, or may be, the newer one (`MachineDeployOffer.warning`).
    /// `asking` is the offer as it was when the button was pressed: the dialog names its two builds, and `onConfirm` gets
    /// those two, whatever the computer or the hub runs by then.
    func machineDeployConfirmation(_ name: String, asking: Binding<MachineDeployOffer?>, onConfirm: @escaping (NodeBuilds) async -> Void) -> some View {
        let isPresented = Binding { asking.wrappedValue != nil } set: { if !$0 { asking.wrappedValue = nil } }
        return accessibleConfirmationDialog(Text(asking.wrappedValue?.title(name) ?? ""), isPresented: isPresented, titleVisibility: .visible,
                                            hasCancel: true, requiresVisibleCancel: true, presenting: asking.wrappedValue) { offer in
            Button(offer.action, role: offer.goesBack ? .destructive : nil) { Task { await onConfirm(offer.builds) } }
                .accessibilityIdentifier("machine.deploy.confirm")
            Button("Cancel", role: .cancel) {}
        } message: { offer in
            Text(offer.warning ?? offer.message)
        }
    }
}
