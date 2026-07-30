// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "OKDisk",
    platforms: [
        .macOS(.v13)
    ],
    products: [
        .library(name: "OKDiskCore", targets: ["OKDiskCore"]),
        .executable(name: "OKDiskApp", targets: ["OKDiskApp"]),
        .executable(name: "OKDiskVirtualCLI", targets: ["OKDiskVirtualCLI"]),
        .executable(name: "OKDiskCoreTests", targets: ["OKDiskCoreTests"]),
        .executable(name: "OKDiskE2ETests", targets: ["OKDiskE2ETests"])
    ],
    targets: [
        .target(
            name: "OKDiskCore",
            path: "Sources/OKDiskCore"
        ),
        .executableTarget(
            name: "OKDiskApp",
            dependencies: ["OKDiskCore"],
            path: "Sources/OKDiskApp"
        ),
        .executableTarget(
            name: "OKDiskVirtualCLI",
            dependencies: ["OKDiskCore"],
            path: "Sources/OKDiskVirtualCLI"
        ),
        .executableTarget(
            name: "OKDiskCoreTests",
            dependencies: ["OKDiskCore"],
            path: "Tests/OKDiskCoreTests"
        ),
        .executableTarget(
            name: "OKDiskE2ETests",
            dependencies: ["OKDiskCore"],
            path: "Tests/OKDiskE2ETests"
        )
    ],
    swiftLanguageModes: [.v5]
)
