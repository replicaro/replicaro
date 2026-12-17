package engines

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/local/replicaro/appdata"
	"github.com/local/replicaro/integrations"
	"github.com/local/replicaro/models"
	"github.com/local/replicaro/vaultidentity"
)

// WebDAV is an ordinary connector for both engines, like SFTP: Kopia uses its
// native WebDAV storage and Restic reaches the server through its native
// rclone backend (see prepareResticStorage). It is not one of the OAuth
// Restic-rclone providers, so IsResticRcloneConnector stays false for it.
var supportedStorageConnectors = map[string]bool{
	"fs": true, "sftp": true, "s3": true, "azblob": true, "gcs": true, "webdav": true,
}

// userSafeConnectorError carries only a fixed connector option name/value and
// static recovery direction, or Restic's own report that it couldn't open the
// vault for a restore (see resticTree), which the restore command would print
// into the same log. It is safe to preserve through an engine's preparation
// boundary; all other private preparation failures use a generic output-free
// public error.
type userSafeConnectorError struct {
	message string
	// cause is kept only for errors.As on a typed error with the same
	// user-safe message, such as *RcloneRemoteError.
	cause error
}

func (err *userSafeConnectorError) Error() string { return err.message }
func (err *userSafeConnectorError) Unwrap() error { return err.cause }

func SupportsConnector(engine, connector string) bool {
	if !models.ValidEngine(engine) {
		return false
	}
	connector = strings.ToLower(strings.TrimSpace(connector))
	if IsResticRcloneConnector(connector) {
		// Every Restic-rclone connector is available to Restic whether or not our
		// test runners cover it; don't gate availability on runner coverage.
		// Restic's own capability checks still apply.
		return engine == ResticID
	}
	return supportedStorageConnectors[connector]
}

// NormalizeConnectorOptions applies only defaults supported by the selected
// native engine and rejects an explicitly supplied option that engine cannot
// consume. This keeps the shared UI catalog from leaking another engine's
// settings into native connector validation.
func NormalizeConnectorOptions(engine string, integration integrations.Integration, provided map[string]string) (map[string]string, error) {
	if engine == ResticID && integration.ID == RcloneRemoteConnector {
		// Run the connector's coded checks before the catalog's generic
		// "is required" and true/false checks, so a missing or malformed
		// setting gets the error the UI can translate.
		if _, err := normalizeRcloneRemoteOptions(provided, true); err != nil {
			return nil, err
		}
		variables, err := ParseRcloneRemoteEnvironment(provided[RcloneRemoteEnvironmentOption])
		if err != nil {
			return nil, err
		}
		if err := ValidateRcloneRemoteEnvironmentNamesForSave(variables); err != nil {
			return nil, err
		}
	}
	normalized, err := NormalizeStorageOptions(integration, provided)
	if err != nil {
		return nil, err
	}
	if IsResticRcloneConnector(integration.ID) {
		if engine != ResticID {
			return nil, fmt.Errorf("%s does not support %s vault storage", engine, integration.ID)
		}
		return NormalizeRcloneProviderOptions(integration.ID, normalized)
	}
	for key := range provided {
		if !storageOptionSupported(engine, integration.ID, key) {
			return nil, fmt.Errorf("%s does not support %s option %q", engine, integration.ID, key)
		}
	}
	for _, option := range integration.Options {
		if !storageOptionSupported(engine, integration.ID, option.Key) {
			delete(normalized, option.Key)
		}
	}
	return normalized, nil
}

// NormalizeStorageOptions applies the catalog's engine-neutral defaults and
// rejects options the catalog doesn't list. It runs only when connector
// settings are entered or changed (create, Check/connect of an existing vault
// and their retries, credential updates), never when a saved vault is used.
func NormalizeStorageOptions(integration integrations.Integration, provided map[string]string) (map[string]string, error) {
	normalized, err := integrations.NormalizeOptions(integration, provided)
	if err != nil {
		return nil, err
	}
	if integration.ID == "sftp" {
		if err := validateSFTPSignIn(normalized); err != nil {
			return nil, err
		}
	}
	return normalized, nil
}

// validateSFTPSignIn requires an SFTP key file or SSH agent socket.
//
// Every vault also gets the rclone recovery sidecar, which signs in to the
// server separately from the engine. On Linux, macOS and in Docker, rclone can
// only use an agent if we hand it the socket (child processes don't inherit
// SSH_AUTH_SOCK), and it doesn't read OpenSSH's default keys or ~/.ssh/config
// the way ssh does for Restic and Kopia's external mode. A vault with both
// fields blank would pass validation and then fail at the sidecar preflight
// with only the generic sidecar error. On Windows, rclone and OpenSSH can fall
// back to Pageant or the Windows OpenSSH agent pipe, but we still ask for one
// of the two fields so the vault states how it signs in instead of depending
// on whichever agent happens to be running.
//
// This lives here rather than in ValidateStorageOptions so it only runs when
// the settings are entered or changed. Vaults saved before this rule keep
// running with their saved settings. Only blankness is trimmed; the key
// filename itself is passed on exactly as entered.
func validateSFTPSignIn(options map[string]string) error {
	if strings.TrimSpace(options["identity"]) == "" && strings.TrimSpace(options["ssh_auth_sock"]) == "" {
		return errors.New("SFTP vaults need an SSH identity/key file or an SSH agent socket.")
	}
	return nil
}

// ValidateStorageOptions rejects ambiguous authentication combinations before
// any connector is used to inspect or mutate a remote vault.
func ValidateStorageOptions(connector string, options map[string]string) error {
	switch strings.ToLower(strings.TrimSpace(connector)) {
	case "s3":
		if err := validateStoragePort(options["port"]); err != nil {
			return fmt.Errorf("S3 port: %w", err)
		}
		if root := options["root"]; root != "" && !strings.HasPrefix(root, "/") {
			return fmt.Errorf("S3 root must be an absolute bucket path")
		}
	case "sftp":
		if err := validateStoragePort(options["port"]); err != nil {
			return fmt.Errorf("SFTP port: %w", err)
		}
		if err := validateSFTPPrivateKeyFormat(options); err != nil {
			return err
		}
		if strings.TrimSpace(options["root"]) != "" {
			return fmt.Errorf("SFTP root overrides are unsupported; use the vault path and path mode")
		}
		mode := strings.ToLower(strings.TrimSpace(options["path_mode"]))
		if mode != "" && mode != "home" && mode != "absolute" {
			return fmt.Errorf("SFTP path mode must be home or absolute")
		}
	case "azblob":
		connection := strings.TrimSpace(options["connection_string"])
		connectionParts := splitConnectionString(connection)
		if connectionParts["usedevelopmentstorage"] != "" || connectionParts["developmentstorageproxyuri"] != "" {
			return fmt.Errorf("Azure development storage connection strings are unsupported; use an explicit endpoint")
		}
		account := strings.TrimSpace(options["account_name"])
		key := strings.TrimSpace(options["account_key"])
		if connection != "" && (account != "" || key != "" || strings.TrimSpace(options["endpoint"]) != "") {
			return fmt.Errorf("Azure connection strings cannot be combined with account credentials or a separate endpoint")
		}
		if connection == "" && (account == "" || key == "") {
			return fmt.Errorf("Azure requires a connection string or an account name and key")
		}
	case "webdav":
		if err := validateStoragePort(options["port"]); err != nil {
			return fmt.Errorf("WebDAV port: %w", err)
		}
		// Kopia asks for a missing WebDAV account password on standard input,
		// which would hang a background command, and neither engine can sign in
		// without both. The form requires them too, but the API must not rely
		// on that.
		if strings.TrimSpace(options["username"]) == "" {
			return fmt.Errorf("WebDAV username is required")
		}
		if strings.TrimSpace(options["password"]) == "" {
			return fmt.Errorf("WebDAV account password is required")
		}
		// Kopia takes the whole value from its environment, but rclone reads the
		// WebDAV account password through "rclone obscure -", which stops at the
		// first line break, so the two engines would sign in with different
		// values. The username is held to the same rule. Never echo either value.
		if strings.ContainsAny(options["username"], "\r\n\x00") {
			return fmt.Errorf("WebDAV username cannot contain line breaks or NUL characters")
		}
		if strings.ContainsAny(options["password"], "\r\n\x00") {
			return fmt.Errorf("WebDAV account password cannot contain line breaks or NUL characters")
		}
	case "gcs":
		file := strings.TrimSpace(options["credentials_file"])
		data := strings.TrimSpace(options["credentials_json"])
		if file != "" && data != "" {
			return fmt.Errorf("Google Cloud Storage accepts either a credentials file or credentials JSON, not both")
		}
	}
	return nil
}

func validateSFTPPrivateKeyFormat(options map[string]string) error {
	const guidance = "PuTTY .ppk keys are not supported by the selected native SFTP tools; export the key in unencrypted OpenSSH private-key format"
	// Test blankness separately: trimming an admitted filename can validate one
	// key and then deliver another to the native engine or sidecar reader.
	if identity := options["identity"]; strings.TrimSpace(identity) != "" {
		if strings.EqualFold(filepath.Ext(identity), ".ppk") {
			return fmt.Errorf("%s", guidance)
		}
		if isPuTTYPrivateKey(readPrivateKeyPrefix(identity)) {
			return fmt.Errorf("%s", guidance)
		}
	}
	return nil
}

func isPuTTYPrivateKey(data []byte) bool {
	if len(data) > 1024 {
		data = data[:1024]
	}
	firstLine := strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
	return strings.HasPrefix(firstLine, "PuTTY-User-Key-File-")
}

func readPrivateKeyPrefix(path string) []byte {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	data := make([]byte, 1024)
	n, _ := file.Read(data)
	return data[:n]
}

func ValidateConnectorOptions(engine, connector string, options map[string]string) error {
	connector = strings.ToLower(strings.TrimSpace(connector))
	if !SupportsConnector(engine, connector) {
		return fmt.Errorf("%s does not support %s vault storage", engine, connector)
	}
	if IsResticRcloneConnector(connector) {
		_, err := NormalizeRcloneProviderOptions(connector, options)
		return err
	}
	if err := ValidateStorageOptions(connector, options); err != nil {
		return err
	}
	switch connector {
	case "sftp":
		if identity := options["identity"]; strings.EqualFold(filepath.Ext(identity), ".ppk") {
			return fmt.Errorf("PuTTY .ppk keys are not supported by the selected native SFTP tools; export the key in unencrypted OpenSSH private-key format")
		}
		if engine == KopiaID && boolOption(options, "insecure_ignore_host_key") {
			if err := validateKopiaSFTPIdentityPath(sftpIdentityFile(options)); err != nil {
				return err
			}
		}
	case "azblob":
		account, key := azureCredentials(options)
		if account == "" {
			return fmt.Errorf("Azure account name is required for %s", engine)
		}
		if key == "" && azureSASToken(options) == "" {
			return fmt.Errorf("Azure account key or SAS token is required for %s", engine)
		}
		if endpoint := strings.TrimSpace(options["endpoint"]); endpoint != "" {
			if err := validateAzureEngineEndpoint(engine, endpoint, account); err != nil {
				return fmt.Errorf("%s Azure endpoint: %w", engine, err)
			}
		}
		connection := splitConnectionString(options["connection_string"])
		if protocol := strings.ToLower(strings.TrimSpace(connection["defaultendpointsprotocol"])); protocol != "" && protocol != "https" {
			return fmt.Errorf("%s Azure connection strings require HTTPS endpoints", engine)
		}
		if endpoint := strings.TrimSpace(connection["blobendpoint"]); endpoint != "" {
			if err := validateAzureEngineEndpoint(engine, endpoint, account); err != nil {
				return fmt.Errorf("%s Azure connection string endpoint: %w", engine, err)
			}
		}
		if suffix := strings.TrimSpace(connection["endpointsuffix"]); suffix != "" {
			if err := validateAzureEngineEndpoint(engine, "https://"+account+".blob."+suffix, account); err != nil {
				return fmt.Errorf("%s Azure connection string endpoint suffix: %w", engine, err)
			}
		}
	case "gcs":
		if engine == KopiaID && strings.TrimSpace(options["endpoint"]) != "" {
			return fmt.Errorf("Kopia GCS does not support custom endpoints")
		}
		if engine == ResticID && strings.TrimSpace(options["endpoint"]) != "" {
			return fmt.Errorf("Restic GCS does not support custom endpoints")
		}
	case "s3":
		storageClass := strings.ToUpper(strings.TrimSpace(options["storage_class"]))
		if engine == ResticID && (storageClass == models.ArchiveWriteClassGlacier || storageClass == models.ArchiveWriteClassDeepArchive) {
			return &userSafeConnectorError{message: fmt.Sprintf("Storage class %s requires the cold storage option; change your storage type to cold storage from the top of the window", storageClass)}
		}
		if strings.TrimSpace(options["sse_customer_key"]) != "" {
			return fmt.Errorf("%s S3 does not support customer-provided SSE keys", engine)
		}
	}
	return nil
}

// validateKopiaSFTPIdentityPath checks a key path that will go to the system
// ssh inside Kopia's --ssh-args string. That only happens for Kopia with
// host-key verification disabled; with verification on, Kopia's own client
// takes the path as one --keyfile argument, and Restic gets it quoted, so both
// callers check the engine and the option before calling this.
//
// Pinned Kopia splits --ssh-args on every ASCII space and has no quote
// handling, so "-i D:\My Keys\id_ed25519" reaches ssh as "-i D:\My" plus a
// stray "Keys\id_ed25519" that ssh reads as the host name. Quoting the path or
// copying the key to another name would not give ssh the path the user chose,
// so a path with an ASCII space is refused here with advice instead of failing
// later with ssh's confusing messages. Tabs and other Unicode whitespace are
// not split by Kopia and reach ssh unchanged (kopia_sftp_pinned_test.go), so
// they stay allowed. Quotes, CR, LF and NUL can't be passed safely either.
//
// Do not make spaced paths work here (for example through an environment
// variable that ssh expands) without a product decision: Kopia saves the
// --ssh-args string in its repository config, so every later Kopia command,
// including one run by hand, would then depend on that variable.
func validateKopiaSFTPIdentityPath(identity string) error {
	if strings.Contains(identity, " ") {
		return fmt.Errorf("Kopia cannot use an SSH identity path containing a space when host-key verification is disabled. You can either enable host-key verification, use an SSH agent, choose another key path, or switch the engine to Restic.")
	}
	if strings.ContainsAny(identity, "\x00\r\n\"") {
		return fmt.Errorf("Kopia cannot use an SSH identity path containing a quote, newline, or NUL when host-key verification is disabled. You can either enable host-key verification, use an SSH agent, choose another key path, or switch the engine to Restic.")
	}
	return nil
}

func validateStoragePort(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("must be a number from 1 to 65535")
	}
	return nil
}

func normalizedStorageRepository(repo models.Repository, engine string) models.Repository {
	if strings.TrimSpace(repo.Engine) == "" {
		repo.Engine = engine
	}
	if strings.TrimSpace(repo.Connector) == "" {
		repo.Connector = "fs"
	}
	if repo.ConnectorOptions == nil {
		repo.ConnectorOptions = map[string]string{}
	}
	return repo
}

func storageProviderDescriptors(engine string) []ProviderDescriptor {
	catalog, err := integrations.Load()
	if err != nil {
		return nil
	}
	providers := make([]ProviderDescriptor, 0, len(catalog.Integrations))
	for _, provider := range catalog.Integrations {
		fields := make([]string, 0, len(provider.Options))
		for _, option := range provider.Options {
			if storageOptionSupported(engine, provider.ID, option.Key) {
				fields = append(fields, option.Key)
			}
		}
		providers = append(providers, ProviderDescriptor{
			ID: provider.ID, Label: provider.Label,
			Description: provider.Description,
			Supported:   SupportsConnector(engine, provider.ID),
			Fields:      fields,
		})
	}
	return providers
}

func storageOptionSupported(engine, connector, key string) bool {
	if IsResticRcloneConnector(connector) {
		if engine != ResticID {
			return false
		}
		provider, _ := RcloneProvider(connector)
		for _, field := range provider.Fields {
			if key == field {
				return true
			}
		}
		return false
	}
	unsupported := map[string]bool{}
	switch connector {
	case "s3":
		unsupported["sse_customer_key"] = true
		if engine == KopiaID {
			unsupported["storage_class"] = true
		}
	case "gcs":
		if engine == KopiaID || engine == ResticID {
			unsupported["endpoint"] = true
		}
	}
	return !unsupported[key]
}

func effectiveAddress(repo models.Repository) (vaultidentity.EffectiveAddress, error) {
	return validatedConnectorAddress(repo.Engine, repo.Connector, repo.Location, repo.ConnectorOptions)
}

func ValidateConnectorAddress(engine, connector, location string, options map[string]string) error {
	_, err := validatedConnectorAddress(engine, connector, location, options)
	return err
}

func validatedConnectorAddress(engine, connector, location string, options map[string]string) (vaultidentity.EffectiveAddress, error) {
	if err := ValidateConnectorOptions(engine, connector, options); err != nil {
		return vaultidentity.EffectiveAddress{}, err
	}
	address, err := vaultidentity.ResolveEffectiveAddress(connector, location, options)
	if err != nil {
		return vaultidentity.EffectiveAddress{}, err
	}
	if engine == KopiaID && connector == "sftp" && strings.TrimSpace(address.Username) == "" {
		return vaultidentity.EffectiveAddress{}, fmt.Errorf("SFTP username is required for Kopia")
	}
	// Restic starts ssh with the host as its first argument, so a host that
	// begins with "-" would be read by ssh as an option. No real host name
	// starts with "-". The user name is passed after -l and is safe, and Kopia
	// already rejects such a host in its own argument parser.
	if engine == ResticID && connector == "sftp" && strings.HasPrefix(address.Host, "-") {
		return vaultidentity.EffectiveAddress{}, errSFTPDashHost
	}
	return address, nil
}

var errSFTPDashHost = errors.New(`SFTP host cannot start with "-"`)

// ValidateSFTPHost refuses an SFTP host that starts with "-", whatever the
// engine. Connecting an existing vault reads its recovery metadata before the
// engine is known, and creating a Kopia vault doesn't get the Restic check in
// the address validation; without this check such a host would only show up
// as a generic failed command. Other address problems are left to the usual
// validation.
func ValidateSFTPHost(connector, location string, options map[string]string) error {
	if connector != "sftp" {
		return nil
	}
	address, err := vaultidentity.ResolveEffectiveAddress(connector, location, options)
	if err == nil && strings.HasPrefix(address.Host, "-") {
		return errSFTPDashHost
	}
	return nil
}

func splitConnectionString(value string) map[string]string {
	result := map[string]string{}
	for _, item := range strings.Split(value, ";") {
		key, part, ok := strings.Cut(item, "=")
		if ok {
			result[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(part)
		}
	}
	return result
}

func azureCredentials(options map[string]string) (account, key string) {
	account, key = strings.TrimSpace(options["account_name"]), strings.TrimSpace(options["account_key"])
	connection := splitConnectionString(options["connection_string"])
	if connection["accountname"] != "" {
		account = connection["accountname"]
	}
	if connection["accountkey"] != "" {
		key = connection["accountkey"]
	}
	return account, key
}

func azureSASToken(options map[string]string) string {
	connection := splitConnectionString(options["connection_string"])
	return strings.TrimPrefix(strings.TrimSpace(connection["sharedaccesssignature"]), "?")
}

func endpointHost(value string) string {
	value = strings.TrimSpace(value)
	if parsed, err := url.Parse(value); err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(value, "https://"), "http://"), "/")
}

func azureStorageDomain(endpoint, account string) string {
	host := endpointHost(endpoint)
	if host == "" {
		return ""
	}
	host = trimPrefixFold(host, account+".")
	return strings.TrimPrefix(host, ".")
}

func azureResticEndpointSuffix(endpoint, account string) string {
	host := endpointHost(endpoint)
	if host == "" {
		return ""
	}
	host = trimPrefixFold(host, account+".blob.")
	return strings.TrimPrefix(host, ".")
}

func trimPrefixFold(value, prefix string) string {
	if len(value) >= len(prefix) && strings.EqualFold(value[:len(prefix)], prefix) {
		return value[len(prefix):]
	}
	return value
}

func validateAzureEngineEndpoint(engine, endpoint, account string) error {
	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("must be an HTTPS account endpoint without credentials, a path, query, or fragment")
	}
	prefix := strings.ToLower(account) + "."
	if engine == ResticID {
		prefix += "blob."
	}
	if !strings.HasPrefix(strings.ToLower(parsed.Hostname()), prefix) || len(parsed.Hostname()) <= len(prefix) {
		if engine == ResticID {
			return fmt.Errorf("must begin with the configured account name and .blob")
		}
		return fmt.Errorf("must begin with the configured account name")
	}
	return nil
}

func remotePath(prefix string) string {
	if prefix = strings.Trim(strings.ReplaceAll(prefix, "\\", "/"), "/"); prefix == "" {
		return ""
	}
	return prefix
}

func sftpHostPort(address vaultidentity.EffectiveAddress) string {
	host := address.Host
	if strings.Contains(host, ":") {
		host = "[" + strings.Trim(host, "[]") + "]"
	}
	return net.JoinHostPort(strings.Trim(host, "[]"), address.Port)
}

func materializeGCSCredentials(repo models.Repository) (string, error) {
	// This is the native reader's filename, not JSON loaded by Replicaro.
	// Preserve its exact spelling; blankness must not become path normalization.
	if path := repo.ConnectorOptions["credentials_file"]; strings.TrimSpace(path) != "" {
		return path, nil
	}
	data := strings.TrimSpace(repo.ConnectorOptions["credentials_json"])
	if data == "" {
		return "", nil
	}
	return materializeCredentialFile(repo, "gcs-credentials.json", data)
}

// sftpIdentityFile returns the SFTP key filename exactly as entered, or "" when
// the field is blank. Only the blankness test trims; the native engine must get
// the same filename that validation looked at.
func sftpIdentityFile(options map[string]string) string {
	if path := options["identity"]; strings.TrimSpace(path) != "" {
		return path
	}
	return ""
}

func materializeCredentialFile(repo models.Repository, name, data string) (string, error) {
	directory, err := appdata.Directory(filepath.Join("engines", repo.Engine, repo.ID, "credentials"))
	if err != nil {
		return "", err
	}
	temporary, err := os.CreateTemp(directory, name+"-*")
	if err != nil {
		return "", err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return "", err
	}
	if _, err := temporary.WriteString(data); err != nil {
		_ = temporary.Close()
		return "", err
	}
	if err := temporary.Close(); err != nil {
		return "", err
	}
	destination := filepath.Join(directory, name)
	if err := appdata.AtomicReplace(temporaryPath, destination); err != nil {
		return "", err
	}
	return destination, nil
}

func boolOption(options map[string]string, key string) bool {
	value, _ := strconv.ParseBool(strings.TrimSpace(options[key]))
	return value
}
