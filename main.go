package main

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type Package struct {
	Name         string
	Version      string
	Architecture string
	Maintainer   string
	Source       string
	Homepage     string
	Depends      []string
	Priority     string
	Section      string
	Filename     string
	Size         int64
	SHA256       string
	SHA1         string
	MD5sum       string
	Description  string
	Repository   string
	Provides     []string // Virtual packages this package provides
	Replaces     []string // Packages this package replaces
}

type PackageResolver struct {
	packages            map[string]*Package
	virtualPackages     map[string]string // virtual package -> real package mapping
	packageReplacements map[string]string // old package -> new package mapping
	baseURL             string
	downloadDir         string
	installOrder        []string
	visited             map[string]bool
	ubuntuRepos         []string
	ubuntuBaseURL       string
	fetchedRepos        map[string]bool
	fetchedAll          bool
}

func NewPackageResolver(baseURL, downloadDir string) *PackageResolver {
	pr := &PackageResolver{
		packages:            make(map[string]*Package),
		virtualPackages:     make(map[string]string),
		packageReplacements: make(map[string]string),
		baseURL:             baseURL,
		downloadDir:         downloadDir,
		visited:             make(map[string]bool),
		fetchedRepos:        make(map[string]bool),
		ubuntuBaseURL:       "http://archive.ubuntu.com/ubuntu",
		ubuntuRepos: []string{
			"dists/jammy/main/binary-amd64/Packages.gz",
			"dists/jammy/universe/binary-amd64/Packages.gz",
			"dists/jammy/restricted/binary-amd64/Packages.gz",
			"dists/jammy/multiverse/binary-amd64/Packages.gz",
			"dists/jammy-updates/main/binary-amd64/Packages.gz",
			"dists/jammy-updates/universe/binary-amd64/Packages.gz",
			"dists/jammy-updates/restricted/binary-amd64/Packages.gz",
			"dists/jammy-updates/multiverse/binary-amd64/Packages.gz",
			"dists/jammy-security/main/binary-amd64/Packages.gz",
			"dists/jammy-security/universe/binary-amd64/Packages.gz",
			"dists/jammy-security/restricted/binary-amd64/Packages.gz",
			"dists/jammy-security/multiverse/binary-amd64/Packages.gz",
		},
	}

	// Initialize known package replacements for Ubuntu 22.04
	pr.initializePackageReplacements()

	return pr
}

func (pr *PackageResolver) initializePackageReplacements() {
	// Common package replacements in Ubuntu 22.04
	pr.packageReplacements["libgcc1"] = "libgcc-s1"
	pr.packageReplacements["libssl1.1"] = "libssl3"
	pr.packageReplacements["python3.8"] = "python3.10"
	pr.packageReplacements["python3.9"] = "python3.10"
	pr.packageReplacements["libpython3.8"] = "libpython3.10"
	pr.packageReplacements["libpython3.9"] = "libpython3.10"
}

func (pr *PackageResolver) parsePackageFile(filename string) error {
	file, err := os.Open(filename)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()

	return pr.parsePackageReader(file, "local")
}

func (pr *PackageResolver) parsePackageReader(reader io.Reader, repository string) error {
	scanner := bufio.NewScanner(reader)

	// Increase buffer size to handle very long lines
	const maxCapacity = 1024 * 1024 // 1MB buffer
	buf := make([]byte, maxCapacity)
	scanner.Buffer(buf, maxCapacity)

	var currentPkg *Package
	var currentField string
	var currentValue strings.Builder

	for scanner.Scan() {
		line := scanner.Text()

		// Handle empty lines (package separator)
		if strings.TrimSpace(line) == "" {
			if currentPkg != nil && currentPkg.Name != "" {
				// Process any pending field
				if currentField != "" {
					pr.setPackageField(currentPkg, currentField, currentValue.String())
				}

				currentPkg.Repository = repository
				pr.addPackage(currentPkg)
			}
			currentPkg = &Package{}
			currentField = ""
			currentValue.Reset()
			continue
		}

		// Handle continuation lines (lines starting with space)
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			if currentField != "" {
				currentValue.WriteString(" ")
				currentValue.WriteString(strings.TrimSpace(line))
			}
			continue
		}

		// Process previous field if exists
		if currentField != "" {
			pr.setPackageField(currentPkg, currentField, currentValue.String())
		}

		// Parse new field
		parts := strings.SplitN(line, ": ", 2)
		if len(parts) != 2 {
			currentField = ""
			currentValue.Reset()
			continue
		}

		currentField = parts[0]
		currentValue.Reset()
		currentValue.WriteString(parts[1])

		// Handle Package field specially to create new package
		if currentField == "Package" {
			currentPkg = &Package{}
			currentPkg.Name = parts[1]
		}
	}

	// Handle the last package
	if currentPkg != nil && currentPkg.Name != "" {
		if currentField != "" {
			pr.setPackageField(currentPkg, currentField, currentValue.String())
		}
		currentPkg.Repository = repository
		pr.addPackage(currentPkg)
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scanner error: %w", err)
	}

	return nil
}

func (pr *PackageResolver) addPackage(pkg *Package) {
	// Only add if we don't already have this package or if this is a newer version
	existing, exists := pr.packages[pkg.Name]
	if !exists || pr.isNewerVersion(pkg.Version, existing.Version) {
		pr.packages[pkg.Name] = pkg

		// Register virtual packages
		for _, provided := range pkg.Provides {
			pr.virtualPackages[provided] = pkg.Name
		}
	}
}

func (pr *PackageResolver) setPackageField(pkg *Package, field, value string) {
	value = strings.TrimSpace(value)

	switch field {
	case "Version":
		pkg.Version = value
	case "Architecture":
		pkg.Architecture = value
	case "Maintainer":
		pkg.Maintainer = value
	case "Source":
		pkg.Source = value
	case "Homepage":
		pkg.Homepage = value
	case "Depends":
		pkg.Depends = pr.parseDependencies(value)
	case "Provides":
		pkg.Provides = pr.parseCommaSeparatedList(value)
	case "Replaces":
		pkg.Replaces = pr.parseCommaSeparatedList(value)
	case "Priority":
		pkg.Priority = value
	case "Section":
		pkg.Section = value
	case "Filename":
		pkg.Filename = value
	case "Size":
		if size, err := strconv.ParseInt(value, 10, 64); err == nil {
			pkg.Size = size
		}
	case "SHA256":
		pkg.SHA256 = value
	case "SHA1":
		pkg.SHA1 = value
	case "MD5sum":
		pkg.MD5sum = value
	case "Description":
		pkg.Description = value
	}
}

func (pr *PackageResolver) parseCommaSeparatedList(value string) []string {
	if value == "" {
		return nil
	}

	// Remove version constraints
	re := regexp.MustCompile(`\([^)]*\)`)
	cleaned := re.ReplaceAllString(value, "")

	var items []string
	for _, item := range strings.Split(cleaned, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			items = append(items, item)
		}
	}

	return items
}

func (pr *PackageResolver) parseDependencies(deps string) []string {
	if deps == "" {
		return nil
	}

	// Remove version constraints and split by comma
	re := regexp.MustCompile(`\([^)]*\)`)
	cleaned := re.ReplaceAllString(deps, "")

	var dependencies []string
	for _, dep := range strings.Split(cleaned, ",") {
		dep = strings.TrimSpace(dep)
		if dep != "" && !strings.Contains(dep, "|") { // Skip alternative dependencies for now
			// Remove architecture qualifiers like :any, :amd64, etc.
			dep = pr.cleanPackageName(dep)
			dependencies = append(dependencies, dep)
		}
	}

	return dependencies
}

func (pr *PackageResolver) cleanPackageName(pkgName string) string {
	// Remove architecture qualifiers like :any, :amd64, :native
	if idx := strings.Index(pkgName, ":"); idx != -1 {
		pkgName = pkgName[:idx]
	}
	return strings.TrimSpace(pkgName)
}

func (pr *PackageResolver) findPackage(pkgName string) *Package {
	// Clean the package name
	cleanName := pr.cleanPackageName(pkgName)

	// First, try direct lookup
	if pkg, exists := pr.packages[cleanName]; exists {
		return pkg
	}

	// Check if it's a virtual package
	if realPkg, exists := pr.virtualPackages[cleanName]; exists {
		if pkg, exists := pr.packages[realPkg]; exists {
			return pkg
		}
	}

	// Check if it's a replaced package
	if newPkg, exists := pr.packageReplacements[cleanName]; exists {
		if pkg, exists := pr.packages[newPkg]; exists {
			return pkg
		}
	}

	return nil
}

func (pr *PackageResolver) downloadAndParseUbuntuPackages(repoPath string) error {
	if pr.fetchedRepos[repoPath] {
		return nil // Already fetched
	}

	url := pr.ubuntuBaseURL + "/" + repoPath
	fmt.Printf("Downloading Ubuntu package list: %s\n", repoPath)

	resp, err := http.Get(url)
	if err != nil {
		return fmt.Errorf("failed to download %s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to download %s: HTTP %d", url, resp.StatusCode)
	}

	// Decompress gzip content
	gzReader, err := gzip.NewReader(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to create gzip reader: %w", err)
	}
	defer gzReader.Close()

	repoName := strings.Split(repoPath, "/")[1] + "/" + strings.Split(repoPath, "/")[2] // e.g., "jammy/main"

	err = pr.parsePackageReader(gzReader, repoName)
	if err != nil {
		return fmt.Errorf("failed to parse packages from %s: %w", repoPath, err)
	}

	pr.fetchedRepos[repoPath] = true
	return nil
}

func (pr *PackageResolver) isNewerVersion(v1, v2 string) bool {
	// Simple version comparison - in reality, you'd want proper Debian version comparison
	return strings.Compare(v1, v2) > 0
}

func (pr *PackageResolver) fetchAllUbuntuPackages() error {
	if pr.fetchedAll {
		return nil
	}

	fmt.Println("Fetching all Ubuntu standard packages...")

	errors := []string{}
	for _, repo := range pr.ubuntuRepos {
		if err := pr.downloadAndParseUbuntuPackages(repo); err != nil {
			errorMsg := fmt.Sprintf("Failed to fetch %s: %v", repo, err)
			fmt.Printf("Warning: %s\n", errorMsg)
			errors = append(errors, errorMsg)
			continue
		}
	}

	pr.fetchedAll = true
	fmt.Printf("Total packages available: %d\n", len(pr.packages))
	fmt.Printf("Virtual packages registered: %d\n", len(pr.virtualPackages))

	if len(errors) > 0 {
		fmt.Printf("Encountered %d errors while fetching repositories\n", len(errors))
	}

	return nil
}

func (pr *PackageResolver) resolveDependencies(pkgName string) error {
	cleanName := pr.cleanPackageName(pkgName)

	if pr.visited[cleanName] {
		return nil
	}

	pkg := pr.findPackage(cleanName)
	if pkg == nil {
		// Try to fetch all Ubuntu packages if we haven't already
		if !pr.fetchedAll {
			fmt.Printf("Package %s not found locally, fetching from Ubuntu repositories...\n", cleanName)
			if err := pr.fetchAllUbuntuPackages(); err != nil {
				return fmt.Errorf("failed to fetch Ubuntu packages: %w", err)
			}

			// Try again after fetching
			pkg = pr.findPackage(cleanName)
		}

		if pkg == nil {
			fmt.Printf("Warning: Package %s not found in Ubuntu 22.04 repositories\n", cleanName)
			return nil
		}
	}

	pr.visited[cleanName] = true

	// Recursively resolve dependencies first
	for _, dep := range pkg.Depends {
		if err := pr.resolveDependencies(dep); err != nil {
			return err
		}
	}

	// Add this package to install order (use the actual package name, not the clean name)
	pr.installOrder = append(pr.installOrder, pkg.Name)
	return nil
}

func (pr *PackageResolver) downloadPackage(pkg *Package) error {
	if pkg.Filename == "" {
		return fmt.Errorf("no filename specified for package %s", pkg.Name)
	}

	var url string
	if pkg.Repository == "local" {
		url = pr.baseURL + "/" + pkg.Filename
	} else {
		url = pr.ubuntuBaseURL + "/" + pkg.Filename
	}

	filename := filepath.Base(pkg.Filename)
	filePath := filepath.Join(pr.downloadDir, filename)

	// Check if file already exists
	if _, err := os.Stat(filePath); err == nil {
		fmt.Printf("Package %s already downloaded\n", pkg.Name)
		return nil
	}

	fmt.Printf("Downloading %s from %s...\n", pkg.Name, pkg.Repository)

	resp, err := http.Get(url)
	if err != nil {
		return fmt.Errorf("failed to download %s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to download %s: HTTP %d", url, resp.StatusCode)
	}

	file, err := os.Create(filePath)
	if err != nil {
		return fmt.Errorf("failed to create file %s: %w", filePath, err)
	}
	defer file.Close()

	_, err = io.Copy(file, resp.Body)
	if err != nil {
		return fmt.Errorf("failed to write file %s: %w", filePath, err)
	}

	fmt.Printf("Downloaded %s (%d bytes)\n", pkg.Name, pkg.Size)
	return nil
}

func (pr *PackageResolver) downloadAllPackages() error {
	// Create download directory
	if err := os.MkdirAll(pr.downloadDir, 0755); err != nil {
		return fmt.Errorf("failed to create download directory: %w", err)
	}

	for _, pkgName := range pr.installOrder {
		pkg := pr.packages[pkgName]
		if err := pr.downloadPackage(pkg); err != nil {
			fmt.Printf("Error downloading %s: %v\n", pkgName, err)
			continue
		}
	}

	return nil
}

func (pr *PackageResolver) createInstallScript() error {
	scriptPath := filepath.Join(pr.downloadDir, "install_packages.sh")
	file, err := os.Create(scriptPath)
	if err != nil {
		return fmt.Errorf("failed to create install script: %w", err)
	}
	defer file.Close()

	file.WriteString("#!/bin/bash\n")
	file.WriteString("# Auto-generated package installation script\n")
	file.WriteString("# For Ubuntu 22.04 (Jammy) amd64 - OFFLINE INSTALLATION\n")
	file.WriteString("# All packages are included as .deb files\n")
	file.WriteString("# Run with: sudo bash install_packages.sh\n\n")
	file.WriteString("set -e\n\n")
	file.WriteString("SCRIPT_DIR=\"$(cd \"$(dirname \"${BASH_SOURCE[0]}\")\" && pwd)\"\n")
	file.WriteString("cd \"$SCRIPT_DIR\"\n\n")

	file.WriteString("echo \"Installing packages in dependency order...\"\n")
	file.WriteString("echo \"Total packages to install: " + fmt.Sprintf("%d", len(pr.installOrder)) + "\"\n\n")

	// Install ALL packages with dpkg in dependency order (no apt commands)
	for i, pkgName := range pr.installOrder {
		pkg := pr.packages[pkgName]
		if pkg.Filename != "" {
			filename := filepath.Base(pkg.Filename)
			file.WriteString(fmt.Sprintf("echo \"[%d/%d] Installing %s (%s)...\"\n",
				i+1, len(pr.installOrder), pkgName, pkg.Repository))
			file.WriteString(fmt.Sprintf("if [ -f \"%s\" ]; then\n", filename))
			file.WriteString(fmt.Sprintf("  dpkg -i \"%s\" 2>/dev/null || {\n", filename))
			file.WriteString("    echo \"  Package had dependency issues, will be resolved later\"\n")
			file.WriteString("  }\n")
			file.WriteString("else\n")
			file.WriteString(fmt.Sprintf("  echo \"  Warning: %s not found, skipping\"\n", filename))
			file.WriteString("fi\n\n")
		}
	}

	// Fix any remaining dependency issues
	file.WriteString("echo \"Fixing any remaining dependency issues...\"\n")
	file.WriteString("dpkg --configure -a\n\n")

	// Final verification
	file.WriteString("echo \"Verifying installation...\"\n")
	file.WriteString("failed_packages=()\n")
	for _, pkgName := range pr.installOrder {
		file.WriteString(fmt.Sprintf("if ! dpkg -l | grep -q \"^ii  %s \"; then\n", pkgName))
		file.WriteString(fmt.Sprintf("  failed_packages+=(\"%s\")\n", pkgName))
		file.WriteString("fi\n")
	}
	file.WriteString("\nif [ ${#failed_packages[@]} -eq 0 ]; then\n")
	file.WriteString("  echo \"✓ All packages installed successfully!\"\n")
	file.WriteString("else\n")
	file.WriteString("  echo \"⚠ The following packages failed to install:\"\n")
	file.WriteString("  for pkg in \"${failed_packages[@]}\"; do\n")
	file.WriteString("    echo \"  - $pkg\"\n")
	file.WriteString("  done\n")
	file.WriteString("  echo \"You may need to resolve these manually.\"\n")
	file.WriteString("  exit 1\n")
	file.WriteString("fi\n\n")

	file.WriteString("echo \"Installation complete!\"\n")

	// Make script executable
	os.Chmod(scriptPath, 0755)
	fmt.Printf("Created install script: %s\n", scriptPath)
	return nil
}

func (pr *PackageResolver) printSummary() {
	localCount := 0
	ubuntuCount := 0
	totalSize := int64(0)

	for _, pkgName := range pr.installOrder {
		pkg := pr.packages[pkgName]
		totalSize += pkg.Size
		if pkg.Repository == "local" {
			localCount++
		} else {
			ubuntuCount++
		}
	}

	fmt.Printf("\nPackage Summary:\n")
	fmt.Printf("- Local packages: %d\n", localCount)
	fmt.Printf("- Ubuntu standard packages: %d\n", ubuntuCount)
	fmt.Printf("- Total packages: %d\n", len(pr.installOrder))
	fmt.Printf("- Total download size: %.2f MB\n", float64(totalSize)/(1024*1024))

	fmt.Printf("\nInstall order:\n")
	for i, pkgName := range pr.installOrder {
		pkg := pr.packages[pkgName]
		fmt.Printf("%d. %s (%s) - %.2f KB\n", i+1, pkgName, pkg.Repository, float64(pkg.Size)/1024)
	}
}

func main() {
	if len(os.Args) < 3 {
		fmt.Printf("Usage: %s <packages_file> <package_name> [--install] [--base-url=URL] [--download-dir=DIR]\n", os.Args[0])
		fmt.Println("Example: go run package_resolver.go Packages ni-daqmx-ef --base-url=http://archive.ubuntu.com/ubuntu --download-dir=./downloads")
		os.Exit(1)
	}

	packagesFile := os.Args[1]
	targetPackage := os.Args[2]

	var install bool
	baseURL := "https://download.ni.com/ni-linux-desktop/2025/Q3/deb/ni/jammy"
	downloadDir := "./downloads"

	// Parse command line arguments
	for i := 3; i < len(os.Args); i++ {
		arg := os.Args[i]
		if arg == "--install" {
			install = true
		} else if strings.HasPrefix(arg, "--base-url=") {
			baseURL = strings.TrimPrefix(arg, "--base-url=")
		} else if strings.HasPrefix(arg, "--download-dir=") {
			downloadDir = strings.TrimPrefix(arg, "--download-dir=")
		}
	}

	resolver := NewPackageResolver(baseURL, downloadDir)

	// Parse package file
	fmt.Printf("Parsing package file: %s\n", packagesFile)
	if err := resolver.parsePackageFile(packagesFile); err != nil {
		fmt.Printf("Error parsing package file: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Loaded %d local packages\n", len(resolver.packages))

	// Resolve dependencies (this will automatically fetch Ubuntu packages as needed)
	fmt.Printf("Resolving dependencies for: %s\n", targetPackage)
	if err := resolver.resolveDependencies(targetPackage); err != nil {
		fmt.Printf("Error resolving dependencies: %v\n", err)
		os.Exit(1)
	}

	resolver.printSummary()

	// Download packages
	fmt.Println("\nDownloading packages...")
	if err := resolver.downloadAllPackages(); err != nil {
		fmt.Printf("Error downloading packages: %v\n", err)
		os.Exit(1)
	}

	// Create install script
	if err := resolver.createInstallScript(); err != nil {
		fmt.Printf("Error creating install script: %v\n", err)
		os.Exit(1)
	}

	if install {
		fmt.Println("\nTo install packages, run:")
		fmt.Printf("sudo bash %s/install_packages.sh\n", downloadDir)
	}

	fmt.Println("\nDone!")
}
