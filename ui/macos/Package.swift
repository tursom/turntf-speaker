// swift-tools-version: 5.9
import PackageDescription

let package = Package(
    name: "TurntfSpeakerUI",
    platforms: [
        .macOS(.v13)
    ],
    products: [
        .executable(name: "TurntfSpeakerUI", targets: ["TurntfSpeakerUI"])
    ],
    targets: [
        .executableTarget(
            name: "TurntfSpeakerUI",
            path: "Sources/TurntfSpeakerUI"
        )
    ]
)
