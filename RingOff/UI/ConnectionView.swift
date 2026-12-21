import SwiftUI

struct ConnectionView: View {
    @EnvironmentObject private var connection: ServerConnection
    @State private var password = ""
    @FocusState private var focused: Field?
    private enum Field { case address, password }

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    VStack(alignment: .leading, spacing: 14) {
                        Image(systemName: "video.doorbell.fill")
                            .font(.system(size: 36)).foregroundStyle(.indigo)
                            .accessibilityHidden(true)
                        Text("Connect to Ring Off")
                            .font(.largeTitle.bold()).accessibilityAddTraits(.isHeader)
                        Text("Enter the address you use to open Ring Off.")
                            .foregroundStyle(.secondary)
                    }
                    .listRowBackground(Color.clear)
                    .listRowInsets(.init(top: 16, leading: 0, bottom: 12, trailing: 0))
                }
                Section("Server address") {
                    TextField("http://ring-off.local:8080", text: $connection.address)
                        .keyboardType(.URL).textInputAutocapitalization(.never).autocorrectionDisabled()
                        .focused($focused, equals: .address)
                        .onChange(of: connection.address) { _, _ in
                            if !connection.busy { password = ""; connection.editAddress() }
                        }
                        .accessibilityLabel("Server address")
                }
                if connection.needsPassword {
                    Section("Ring Off password") {
                        SecureField("Password", text: $password).textContentType(.password)
                            .focused($focused, equals: .password)
                    }
                }
                Section {
                    Button(action: submit) {
                        HStack {
                            Spacer()
                            if connection.busy { ProgressView() }
                            else { Text(connection.needsPassword ? "Sign in" : "Connect").bold() }
                            Spacer()
                        }
                    }
                    .disabled(connection.busy || connection.address.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ||
                              (connection.needsPassword && password.isEmpty))
                } footer: {
                    if let message = connection.errorMessage { Text(message).foregroundStyle(.red) }
                }
            }
            .disabled(connection.busy)
            .onSubmit(submit)
            .onChange(of: connection.needsPassword) { _, needed in
                if needed { focused = .password }
            }
        }
    }

    private func submit() {
        focused = nil
        Task { await connection.connect(password: password) }
    }
}
