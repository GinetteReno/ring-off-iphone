import SwiftUI

struct CameraStatusOverlay: View {
    let status: CameraStatus?

    var body: some View {
        if let status, status.batteryPercent != nil || status.wifiDBm != nil {
            VStack(alignment: .leading, spacing: 4) {
                ViewThatFits(in: .horizontal) {
                    HStack(spacing: 12) { readings(status) }
                        .fixedSize(horizontal: true, vertical: false)
                    VStack(alignment: .leading, spacing: 4) { readings(status) }
                }
                if let updated = status.updated {
                    // A battery doorbell reports only when it wakes.
                    TimelineView(.everyMinute) { _ in
                        Text("Updated " + Self.age(of: updated))
                            .font(.caption2)
                            .foregroundStyle(.white.opacity(0.75))
                    }
                }
            }
            .font(.caption.weight(.semibold))
            .monospacedDigit()
            .foregroundStyle(.white)
            // In a list row the automatic style would drop the titles.
            .labelStyle(.titleAndIcon)
            .padding(.horizontal, 9)
            .padding(.vertical, 6)
            .background(.black.opacity(0.82), in: RoundedRectangle(cornerRadius: 9))
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(Self.spokenReadings(status))
        }
    }

    @ViewBuilder private func readings(_ status: CameraStatus) -> some View {
        if let percent = status.batteryPercent {
            Label {
                Text(Double(percent) / 100, format: .percent.precision(.fractionLength(0)))
            } icon: {
                Image(systemName: batterySymbol(percent))
            }
        }
        if let strength = status.wifiDBm {
            Label("\(strength) dBm", systemImage: "wifi")
        }
    }

    private func batterySymbol(_ percent: Int) -> String {
        switch percent {
        case ..<13: "battery.0percent"
        case ..<38: "battery.25percent"
        case ..<63: "battery.50percent"
        case ..<88: "battery.75percent"
        default: "battery.100percent"
        }
    }

    /// "just now", "5 mins ago", "2 hrs ago"
    static func age(of date: Date, unitsStyle: Date.RelativeFormatStyle.UnitsStyle = .abbreviated) -> String {
        if Date.now.timeIntervalSince(date) < 60 { return "just now" }
        return date.formatted(.relative(presentation: .numeric, unitsStyle: unitsStyle))
    }

    static func spokenReadings(_ status: CameraStatus?) -> String {
        var readings = [String]()
        if let percent = status?.batteryPercent {
            readings.append("Battery \(percent) percent")
        }
        if let strength = status?.wifiDBm {
            let value = strength < 0 ? "minus \(strength.magnitude)" : String(strength)
            readings.append("Wi-Fi signal \(value) decibels relative to one milliwatt")
        }
        if !readings.isEmpty, let updated = status?.updated {
            readings.append("updated " + age(of: updated, unitsStyle: .wide))
        }
        return readings.joined(separator: ", ")
    }
}
