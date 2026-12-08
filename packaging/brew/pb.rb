class Pb < Formula
  desc "Pure-Go Protocol Buffers compiler, Git module manager, linter, and codegen"
  homepage "https://github.com/greatliontech/pb"
  version "VERSION"
  license "Apache-2.0"

  on_macos do
    on_arm do
      url "https://github.com/greatliontech/pb/releases/download/v#{version}/pb-darwin-arm64", using: :nounzip
      sha256 "CHECKSUM_DARWIN_ARM64"
    end

    on_intel do
      url "https://github.com/greatliontech/pb/releases/download/v#{version}/pb-darwin-amd64", using: :nounzip
      sha256 "CHECKSUM_DARWIN_AMD64"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/greatliontech/pb/releases/download/v#{version}/pb-linux-arm64", using: :nounzip
      sha256 "CHECKSUM_LINUX_ARM64"
    end

    on_intel do
      url "https://github.com/greatliontech/pb/releases/download/v#{version}/pb-linux-amd64", using: :nounzip
      sha256 "CHECKSUM_LINUX_AMD64"
    end
  end

  def install
    binary = if OS.mac?
      Hardware::CPU.arm? ? "pb-darwin-arm64" : "pb-darwin-amd64"
    else
      Hardware::CPU.arm? ? "pb-linux-arm64" : "pb-linux-amd64"
    end
    bin.install binary => "pb"
    chmod 0755, bin/"pb"
    generate_completions_from_executable(bin/"pb", "completion")
  end

  test do
    assert_match "pb v#{version}", shell_output("#{bin}/pb version")
  end
end
