package migrate

import (
	"strings"

	"github.com/greatliontech/pb/internal/check"
)

// Ruleset is the module path of the canonical CEL ruleset imported by migrated `pb.yaml` files (`REQ-mig-rules-and-comments`).
const Ruleset = "github.com/greatliontech/buf-rules"

// rulesetAlias is the alias under which `pb.yaml` imports `Ruleset` (`REQ-mig-rules-and-comments`).
const rulesetAlias = "buf"

// rulesetFactSource is the deterministic report source label for the imported `buf-rules` ruleset.
const rulesetFactSource = "rulesets " + Ruleset

type rulesetRule struct {
	kind   check.Kind
	target check.Target
	tags   string // space-separated Buf categories
}

// lintSelectorTargets reports which comment-anchor target classes (file, package, entity)
// are covered by a canonical lint rule ID or lint category tag in `rulesetRules`.
func lintSelectorTargets(bare string) (hasFile, hasPkg, hasEntity bool) {
	classify := func(t check.Target) {
		switch t {
		case check.TargetFile:
			hasFile = true
		case check.TargetPackage:
			hasPkg = true
		default:
			hasEntity = true
		}
	}
	if r, ok := rulesetRules[bare]; ok && r.kind == check.KindLint {
		classify(r.target)
		return hasFile, hasPkg, hasEntity
	}
	if rulesetTags[check.KindLint][bare] {
		for _, r := range rulesetRules {
			if r.kind != check.KindLint {
				continue
			}
			for _, tag := range strings.Fields(r.tags) {
				if tag == bare {
					classify(r.target)
					break
				}
			}
		}
	}
	return hasFile, hasPkg, hasEntity
}

// rulesetRules catalogs the 113 canonical Buf lint and breaking rules declared by `github.com/greatliontech/buf-rules`
// (verified against `internal/check/testdata/buf` in `TestSpecTablesAndRulesetCorpusSync`).
var rulesetRules = map[string]rulesetRule{
	"COMMENT_ENUM":                                   {check.KindLint, check.TargetEnum, "COMMENTS"},
	"COMMENT_ENUM_VALUE":                             {check.KindLint, check.TargetEnumValue, "COMMENTS"},
	"COMMENT_FIELD":                                  {check.KindLint, check.TargetField, "COMMENTS"},
	"COMMENT_MESSAGE":                                {check.KindLint, check.TargetMessage, "COMMENTS"},
	"COMMENT_ONEOF":                                  {check.KindLint, check.TargetOneof, "COMMENTS"},
	"COMMENT_RPC":                                    {check.KindLint, check.TargetMethod, "COMMENTS"},
	"COMMENT_SERVICE":                                {check.KindLint, check.TargetService, "COMMENTS"},
	"DIRECTORY_SAME_PACKAGE":                         {check.KindLint, check.TargetFile, "MINIMAL BASIC STANDARD"},
	"ENUM_FIRST_VALUE_ZERO":                          {check.KindLint, check.TargetEnum, "BASIC STANDARD"},
	"ENUM_NO_ALLOW_ALIAS":                            {check.KindLint, check.TargetEnum, "BASIC STANDARD"},
	"ENUM_NO_DELETE":                                 {check.KindBreaking, check.TargetEnum, "FILE"},
	"ENUM_PASCAL_CASE":                               {check.KindLint, check.TargetEnum, "BASIC STANDARD"},
	"ENUM_SAME_JSON_FORMAT":                          {check.KindBreaking, check.TargetEnum, "FILE PACKAGE WIRE_JSON"},
	"ENUM_SAME_TYPE":                                 {check.KindBreaking, check.TargetEnum, "FILE PACKAGE"},
	"ENUM_VALUE_NO_DELETE":                           {check.KindBreaking, check.TargetEnumValue, "FILE PACKAGE"},
	"ENUM_VALUE_NO_DELETE_UNLESS_NAME_RESERVED":      {check.KindBreaking, check.TargetEnumValue, "WIRE_JSON"},
	"ENUM_VALUE_NO_DELETE_UNLESS_NUMBER_RESERVED":    {check.KindBreaking, check.TargetEnumValue, "WIRE WIRE_JSON"},
	"ENUM_VALUE_PREFIX":                              {check.KindLint, check.TargetEnumValue, "STANDARD"},
	"ENUM_VALUE_SAME_NAME":                           {check.KindBreaking, check.TargetEnumValue, "FILE PACKAGE WIRE_JSON"},
	"ENUM_VALUE_UPPER_SNAKE_CASE":                    {check.KindLint, check.TargetEnumValue, "BASIC STANDARD"},
	"ENUM_ZERO_VALUE_SUFFIX":                         {check.KindLint, check.TargetEnumValue, "STANDARD"},
	"EXTENSION_MESSAGE_NO_DELETE":                    {check.KindBreaking, check.TargetMessage, "FILE PACKAGE"},
	"EXTENSION_NO_DELETE":                            {check.KindBreaking, check.TargetExtension, "FILE"},
	"FIELD_LOWER_SNAKE_CASE":                         {check.KindLint, check.TargetField, "BASIC STANDARD"},
	"FIELD_NOT_REQUIRED":                             {check.KindLint, check.TargetField, "BASIC STANDARD"},
	"FIELD_NO_DELETE":                                {check.KindBreaking, check.TargetField, "FILE PACKAGE"},
	"FIELD_NO_DELETE_UNLESS_NAME_RESERVED":           {check.KindBreaking, check.TargetField, "WIRE_JSON"},
	"FIELD_NO_DELETE_UNLESS_NUMBER_RESERVED":         {check.KindBreaking, check.TargetField, "WIRE WIRE_JSON"},
	"FIELD_SAME_CARDINALITY":                         {check.KindBreaking, check.TargetField, "FILE PACKAGE"},
	"FIELD_SAME_CPP_STRING_TYPE":                     {check.KindBreaking, check.TargetField, "FILE PACKAGE"},
	"FIELD_SAME_CTYPE":                               {check.KindBreaking, check.TargetField, ""},
	"FIELD_SAME_DEFAULT":                             {check.KindBreaking, check.TargetField, "FILE PACKAGE WIRE_JSON WIRE"},
	"FIELD_SAME_JAVA_UTF8_VALIDATION":                {check.KindBreaking, check.TargetField, "FILE PACKAGE"},
	"FIELD_SAME_JSON_NAME":                           {check.KindBreaking, check.TargetField, "FILE PACKAGE WIRE_JSON"},
	"FIELD_SAME_JSTYPE":                              {check.KindBreaking, check.TargetField, "FILE PACKAGE"},
	"FIELD_SAME_LABEL":                               {check.KindBreaking, check.TargetField, ""},
	"FIELD_SAME_NAME":                                {check.KindBreaking, check.TargetField, "FILE PACKAGE WIRE_JSON"},
	"FIELD_SAME_ONEOF":                               {check.KindBreaking, check.TargetField, "FILE PACKAGE WIRE_JSON WIRE"},
	"FIELD_SAME_TYPE":                                {check.KindBreaking, check.TargetField, "FILE PACKAGE"},
	"FIELD_SAME_UTF8_VALIDATION":                     {check.KindBreaking, check.TargetField, "FILE PACKAGE"},
	"FIELD_WIRE_COMPATIBLE_CARDINALITY":              {check.KindBreaking, check.TargetField, "WIRE"},
	"FIELD_WIRE_COMPATIBLE_TYPE":                     {check.KindBreaking, check.TargetField, "WIRE"},
	"FIELD_WIRE_JSON_COMPATIBLE_CARDINALITY":         {check.KindBreaking, check.TargetField, "WIRE_JSON"},
	"FIELD_WIRE_JSON_COMPATIBLE_TYPE":                {check.KindBreaking, check.TargetField, "WIRE_JSON"},
	"FILE_LOWER_SNAKE_CASE":                          {check.KindLint, check.TargetFile, "STANDARD"},
	"FILE_NO_DELETE":                                 {check.KindBreaking, check.TargetFile, "FILE"},
	"FILE_SAME_CC_ENABLE_ARENAS":                     {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_CC_GENERIC_SERVICES":                  {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_CSHARP_NAMESPACE":                     {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_GO_PACKAGE":                           {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_JAVA_GENERIC_SERVICES":                {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_JAVA_MULTIPLE_FILES":                  {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_JAVA_OUTER_CLASSNAME":                 {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_JAVA_PACKAGE":                         {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_JAVA_STRING_CHECK_UTF8":               {check.KindBreaking, check.TargetFile, ""},
	"FILE_SAME_OBJC_CLASS_PREFIX":                    {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_OPTIMIZE_FOR":                         {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_PACKAGE":                              {check.KindBreaking, check.TargetFile, "FILE PACKAGE WIRE_JSON WIRE"},
	"FILE_SAME_PHP_CLASS_PREFIX":                     {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_PHP_METADATA_NAMESPACE":               {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_PHP_NAMESPACE":                        {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_PY_GENERIC_SERVICES":                  {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_RUBY_PACKAGE":                         {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_SWIFT_PREFIX":                         {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"FILE_SAME_SYNTAX":                               {check.KindBreaking, check.TargetFile, "FILE PACKAGE"},
	"IMPORT_NO_PUBLIC":                               {check.KindLint, check.TargetFile, "BASIC STANDARD"},
	"IMPORT_NO_WEAK":                                 {check.KindLint, check.TargetFile, ""},
	"IMPORT_USED":                                    {check.KindLint, check.TargetFile, "BASIC STANDARD"},
	"MESSAGE_NO_DELETE":                              {check.KindBreaking, check.TargetMessage, "FILE"},
	"MESSAGE_NO_REMOVE_STANDARD_DESCRIPTOR_ACCESSOR": {check.KindBreaking, check.TargetMessage, "FILE PACKAGE"},
	"MESSAGE_PASCAL_CASE":                            {check.KindLint, check.TargetMessage, "BASIC STANDARD"},
	"MESSAGE_SAME_JSON_FORMAT":                       {check.KindBreaking, check.TargetMessage, "FILE PACKAGE WIRE_JSON"},
	"MESSAGE_SAME_MESSAGE_SET_WIRE_FORMAT":           {check.KindBreaking, check.TargetMessage, ""},
	"MESSAGE_SAME_REQUIRED_FIELDS":                   {check.KindBreaking, check.TargetMessage, "FILE PACKAGE WIRE_JSON WIRE"},
	"ONEOF_LOWER_SNAKE_CASE":                         {check.KindLint, check.TargetOneof, "BASIC STANDARD"},
	"ONEOF_NO_DELETE":                                {check.KindBreaking, check.TargetOneof, "FILE PACKAGE"},
	"PACKAGE_DEFINED":                                {check.KindLint, check.TargetFile, "MINIMAL BASIC STANDARD"},
	"PACKAGE_DIRECTORY_MATCH":                        {check.KindLint, check.TargetFile, "MINIMAL BASIC STANDARD"},
	"PACKAGE_ENUM_NO_DELETE":                         {check.KindBreaking, check.TargetEnum, "PACKAGE"},
	"PACKAGE_EXTENSION_NO_DELETE":                    {check.KindBreaking, check.TargetExtension, "PACKAGE"},
	"PACKAGE_LOWER_SNAKE_CASE":                       {check.KindLint, check.TargetFile, "BASIC STANDARD"},
	"PACKAGE_MESSAGE_NO_DELETE":                      {check.KindBreaking, check.TargetMessage, "PACKAGE"},
	"PACKAGE_NO_DELETE":                              {check.KindBreaking, check.TargetPackage, "PACKAGE"},
	"PACKAGE_NO_IMPORT_CYCLE":                        {check.KindLint, check.TargetPackage, "MINIMAL BASIC STANDARD"},
	"PACKAGE_SAME_CSHARP_NAMESPACE":                  {check.KindLint, check.TargetPackage, "BASIC STANDARD"},
	"PACKAGE_SAME_DIRECTORY":                         {check.KindLint, check.TargetPackage, "MINIMAL BASIC STANDARD"},
	"PACKAGE_SAME_GO_PACKAGE":                        {check.KindLint, check.TargetPackage, "BASIC STANDARD"},
	"PACKAGE_SAME_JAVA_MULTIPLE_FILES":               {check.KindLint, check.TargetPackage, "BASIC STANDARD"},
	"PACKAGE_SAME_JAVA_PACKAGE":                      {check.KindLint, check.TargetPackage, "BASIC STANDARD"},
	"PACKAGE_SAME_PHP_NAMESPACE":                     {check.KindLint, check.TargetPackage, "BASIC STANDARD"},
	"PACKAGE_SAME_RUBY_PACKAGE":                      {check.KindLint, check.TargetPackage, "BASIC STANDARD"},
	"PACKAGE_SAME_SWIFT_PREFIX":                      {check.KindLint, check.TargetPackage, "BASIC STANDARD"},
	"PACKAGE_SERVICE_NO_DELETE":                      {check.KindBreaking, check.TargetService, "PACKAGE"},
	"PACKAGE_VERSION_SUFFIX":                         {check.KindLint, check.TargetFile, "STANDARD"},
	"RESERVED_ENUM_NO_DELETE":                        {check.KindBreaking, check.TargetEnum, "FILE PACKAGE WIRE_JSON WIRE"},
	"RESERVED_MESSAGE_NO_DELETE":                     {check.KindBreaking, check.TargetMessage, "FILE PACKAGE WIRE_JSON WIRE"},
	"RPC_NO_CLIENT_STREAMING":                        {check.KindLint, check.TargetMethod, "UNARY_RPC"},
	"RPC_NO_DELETE":                                  {check.KindBreaking, check.TargetMethod, "FILE PACKAGE"},
	"RPC_NO_SERVER_STREAMING":                        {check.KindLint, check.TargetMethod, "UNARY_RPC"},
	"RPC_PASCAL_CASE":                                {check.KindLint, check.TargetMethod, "BASIC STANDARD"},
	"RPC_REQUEST_RESPONSE_UNIQUE":                    {check.KindLint, check.TargetMethod, "STANDARD"},
	"RPC_REQUEST_STANDARD_NAME":                      {check.KindLint, check.TargetMethod, "STANDARD"},
	"RPC_RESPONSE_STANDARD_NAME":                     {check.KindLint, check.TargetMethod, "STANDARD"},
	"RPC_SAME_CLIENT_STREAMING":                      {check.KindBreaking, check.TargetMethod, "FILE PACKAGE WIRE_JSON WIRE"},
	"RPC_SAME_IDEMPOTENCY_LEVEL":                     {check.KindBreaking, check.TargetMethod, "FILE PACKAGE WIRE_JSON WIRE"},
	"RPC_SAME_REQUEST_TYPE":                          {check.KindBreaking, check.TargetMethod, "FILE PACKAGE WIRE_JSON WIRE"},
	"RPC_SAME_RESPONSE_TYPE":                         {check.KindBreaking, check.TargetMethod, "FILE PACKAGE WIRE_JSON WIRE"},
	"RPC_SAME_SERVER_STREAMING":                      {check.KindBreaking, check.TargetMethod, "FILE PACKAGE WIRE_JSON WIRE"},
	"SERVICE_NO_DELETE":                              {check.KindBreaking, check.TargetService, "FILE"},
	"SERVICE_PASCAL_CASE":                            {check.KindLint, check.TargetService, "BASIC STANDARD"},
	"SERVICE_SUFFIX":                                 {check.KindLint, check.TargetService, "STANDARD"},
	"STABLE_PACKAGE_NO_IMPORT_UNSTABLE":              {check.KindLint, check.TargetFile, ""},
	"SYNTAX_SPECIFIED":                               {check.KindLint, check.TargetFile, "BASIC STANDARD"},
}

var rulesetTags = func() map[check.Kind]map[string]bool {
	tags := map[check.Kind]map[string]bool{}
	for _, r := range rulesetRules {
		if tags[r.kind] == nil {
			tags[r.kind] = map[string]bool{}
		}
		for _, t := range strings.Fields(r.tags) {
			tags[r.kind][t] = true
		}
	}
	return tags
}()
