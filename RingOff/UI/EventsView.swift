import SwiftUI

enum EventFilter: String, CaseIterable {
    case all = "All", ding = "Doorbell", motion = "Motion"

    var kind: String? {
        switch self { case .ding: "ding"; case .motion: "motion"; case .all: nil }
    }

    func includes(_ clip: RingRecording) -> Bool { kind == nil || clip.kind == kind }
}

/// The events half of the home list: heading, filter, storage summary and the
/// clips by day. Select mode and Delete All live in the navigation bar.
struct EventsView: View {
    @ObservedObject var library: CameraLibrary
    @ObservedObject var saver: ClipSaver
    @Binding var filter: EventFilter
    let selecting: Bool
    /// The camera half shows the only spinner while nothing has loaded yet.
    let showsLoading: Bool
    let play: (RingRecording) -> Void

    var body: some View {
        let sections = days
        VStack(alignment: .leading, spacing: 10) {
            Text("Events").font(.title2.weight(.bold)).accessibilityAddTraits(.isHeader)
            if !library.recordings.isEmpty {
                Picker("Event type", selection: $filter) {
                    ForEach(EventFilter.allCases, id: \.self) { Text($0.rawValue).tag($0) }
                }
                .pickerStyle(.segmented)
                storageSummary
            }
        }
        .padding(.top, 8)
        .listRowSeparator(.hidden)
        .selectionDisabled()
        Group {
            if let progress = library.deletionProgress {
                ProgressView(value: Double(progress.done), total: Double(max(progress.total, 1))) {
                    Text("Deleting \(progress.done) of \(progress.total) clips…").font(.callout)
                }
            }
            if let error = library.deletionError {
                Label(error, systemImage: "exclamationmark.circle").font(.callout)
            }
            if let error = library.recordingError {
                if library.recordings.isEmpty {
                    LibraryNotice(title: "Events unavailable", icon: "wifi.exclamationmark",
                                  message: error, retry: library.refreshRecordings)
                } else {
                    Label(error, systemImage: "exclamationmark.circle").font(.callout)
                }
            } else if library.recordings.isEmpty {
                if library.loadedRecordings {
                    LibraryNotice(title: "No recorded events", icon: "clock",
                                  message: "Doorbell and motion clips will appear here when Ring Off records them.")
                } else if showsLoading {
                    ProgressView("Loading events…").frame(maxWidth: .infinity)
                }
            } else if sections.isEmpty && library.deletionProgress == nil {
                LibraryNotice(title: "No " + filter.rawValue.lowercased() + " clips", icon: "film",
                              message: "Choose All to see other recorded events.")
            }
        }
        .listRowSeparator(.hidden)
        .selectionDisabled()
        ForEach(sections, id: \.day) { section in
            Section {
                ForEach(section.events) { recording in
                    row(recording)
                }
            } header: {
                Text(dayLabel(section.day)).font(.headline)
                    .foregroundStyle(.primary).textCase(nil).accessibilityAddTraits(.isHeader)
            }
        }
    }

    @ViewBuilder private func row(_ recording: RingRecording) -> some View {
        let content = EventRow(recording: recording, cameraName: library.name(for: recording.deviceID),
                               selecting: selecting)
        Group {
            if selecting {
                content
            } else {
                Button { play(recording) } label: { content }
                    .buttonStyle(.plain)
            }
        }
        .tag(recording.id)
        .swipeActions(edge: .trailing, allowsFullSwipe: true) {
            Button(role: .destructive) { library.delete([recording]) } label: {
                Label("Delete", systemImage: "trash")
            }
            // The app's indigo tint would otherwise colour the destructive action.
            .tint(.red)
        }
        .contextMenu {
            Button { saver.save(recording, from: library) } label: {
                Label("Save to Photos", systemImage: "square.and.arrow.down")
            }
            .disabled(saver.busy)
            Button(role: .destructive) { library.delete([recording]) } label: {
                Label("Delete", systemImage: "trash")
            }
        }
        // VoiceOver does not offer the swipe action on its own.
        .accessibilityAction(named: "Delete") { library.delete([recording]) }
        .accessibilityAction(named: "Save to Photos") { saver.save(recording, from: library) }
    }

    /// The whole list, whatever the filter shows, and how long Ring Off keeps it.
    private var storageSummary: some View {
        let bytes = library.recordings.reduce(Int64(0)) { $0 + max(0, $1.size) }
        return VStack(alignment: .leading, spacing: 2) {
            Text(Self.count(library.recordings.count, "clip") + " · "
                 + bytes.formatted(.byteCount(style: .file)) + " on your Ring Off server")
            if let days = library.retentionDays {
                Text(days > 0 ? "Clips older than \(Self.count(days, "day")) are removed automatically."
                              : "Ring Off keeps clips until you delete them.")
            }
        }
        .font(.footnote).foregroundStyle(.secondary)
        .accessibilityElement(children: .combine)
    }

    static func count(_ count: Int, _ noun: String) -> String {
        "\(count) " + noun + (count == 1 ? "" : "s")
    }

    private var days: [(day: Date, events: [RingRecording])] {
        let events = library.recordings.filter(filter.includes)
        let grouped = Dictionary(grouping: events) { Calendar.current.startOfDay(for: $0.created) }
        return grouped.keys.sorted(by: >).map { ($0, grouped[$0] ?? []) }
    }

    private func dayLabel(_ date: Date) -> String {
        if Calendar.current.isDateInToday(date) { return "Today" }
        if Calendar.current.isDateInYesterday(date) { return "Yesterday" }
        return date.formatted(date: .abbreviated, time: .omitted)
    }
}

private struct EventRow: View {
    let recording: RingRecording
    let cameraName: String
    var selecting = false
    var body: some View {
        HStack(spacing: 14) {
            Image(systemName: recording.isDoorbell ? "bell.fill" : "figure.walk")
                .font(.body.weight(.medium))
                .frame(width: 42, height: 42)
                .foregroundStyle(recording.isDoorbell ? Color.indigo : Color.secondary)
                .background(.quaternary, in: Circle())
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 4) {
                Text(recording.eventTitle).font(.headline)
                Text(cameraName).font(.subheadline).foregroundStyle(.secondary)
            }
            Spacer()
            VStack(alignment: .trailing, spacing: 4) {
                Text(recording.created, style: .time).font(.subheadline).foregroundStyle(.secondary)
                Text(recording.size.formatted(.byteCount(style: .file)))
                    .font(.caption).foregroundStyle(.tertiary)
            }
            if !selecting {
                Image(systemName: "play.circle").foregroundStyle(.secondary)
                    .accessibilityHidden(true)
            }
        }
        .contentShape(Rectangle())
        .padding(.vertical, 5)
        .accessibilityElement(children: .combine)
        .accessibilityHint(selecting ? "" : "Play recording")
    }
}

extension RingRecording {
    var isDoorbell: Bool { kind == "ding" }
    var eventTitle: String { isDoorbell ? "Doorbell ring" : "Motion detected" }
}
