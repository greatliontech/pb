package check

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"path"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cel.dev/cel-go/cel"
	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/pb"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
	"cel.dev/cel-go/ext"
	"cel.dev/cel-go/interpreter"
	"github.com/greatliontech/protoc-go/edition"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	costBase     uint64 = 1_000_000
	costPerEntry uint64 = 10_000
)

func computeCostLimit(totalDecls int) uint64 {
	if totalDecls <= 0 {
		return costBase
	}
	return costBase + costPerEntry*uint64(totalDecls)
}

var reservedBindingNames = func() map[string]bool {
	m := map[string]bool{
		BindFile:     true,
		BindFiles:    true,
		BindPackage:  true,
		BindOld:      true,
		BindNew:      true,
		BindOldFile:  true,
		BindNewFile:  true,
		BindOldFiles: true,
		BindNewFiles: true,
		BindOldPkg:   true,
		BindNewPkg:   true,
		BindParams:   true,
	}
	for _, t := range Targets() {
		m[EntityBinding(t)] = true
	}
	return m
}()

// IsReservedAlias reports whether `alias` collides with a `celEnv: 1` binding name.
func IsReservedAlias(alias string) bool {
	return reservedBindingNames[alias]
}

type libFunction struct {
	name string
	opt  cel.EnvOption
}

type userFunction struct {
	name     string
	overload string
	params   []string
	ptypes   []*cel.Type
	ret      *cel.Type
	prg      cel.Program
	lastCost atomic.Uint64
}

type compiledScope struct {
	opts []cel.EnvOption
	err  error
	busy bool
}

type funcKey struct {
	scope *RulesetScope
	name  string
}

// Env is an initialized, bounded-cost `celEnv: 1` evaluation environment over a `new` schema
// and an optional `old` baseline schema (`REQ-rule-env1-vocabulary`, `REQ-rule-params-and-fixes`).
type Env struct {
	mu          sync.Mutex
	base        *cel.Env
	adapter     types.Adapter
	newSide     *indexedSide
	oldSide     *indexedSide
	featureExts map[protoreflect.FullName]protoreflect.ExtensionType
	limit       uint64
	charged     map[string]bool
	macros      map[string]bool
	scopes      map[*RulesetScope]*compiledScope
	functions   map[funcKey]*userFunction
	byOverload  map[string]*userFunction
}

// NewEnv constructs a `celEnv: 1` instance over `newSet` (and optional `oldSet` for `breaking`),
// completely isolated from `protoregistry.GlobalFiles` and `protoregistry.GlobalTypes` (`REQ-schema-registry-isolation`).
func NewEnv(newSet, oldSet *Set) (*Env, error) {
	if newSet == nil {
		newSet = NewSet(nil)
	}
	stdByOrig, stdList, err := compileEmbeddedLanguageFeatures()
	if err != nil {
		return nil, fmt.Errorf("celEnv 1: %w", err)
	}
	celFiles, newFamily, oldFamily, newFeatureExts, oldFeatureExts, err := buildIsolatedCELFamily(newSet, oldSet, stdByOrig, stdList)
	if err != nil {
		return nil, fmt.Errorf("celEnv 1: %w", err)
	}

	newIndexed := newIndexedSide(newSet, newFamily, newFeatureExts)
	oldIndexed := newIndexedSide(oldSet, oldFamily, oldFeatureExts)

	totalSize := newIndexed.size
	if oldIndexed != nil {
		totalSize += oldIndexed.size
	}

	e := &Env{
		newSide:     newIndexed,
		oldSide:     oldIndexed,
		featureExts: newFeatureExts,
		limit:       computeCostLimit(totalSize),
		charged:     make(map[string]bool),
		macros:      make(map[string]bool),
		scopes:      make(map[*RulesetScope]*compiledScope),
		functions:   make(map[funcKey]*userFunction),
		byOverload:  make(map[string]*userFunction),
	}

	isoReg, err := newIsolatedCELRegistry(celFiles, newFamily, oldFamily)
	if err != nil {
		return nil, fmt.Errorf("celEnv 1: %w", err)
	}

	opts := []cel.EnvOption{
		cel.CustomTypeProvider(isoReg),
		cel.CustomTypeAdapter(isoReg),
		ext.Strings(ext.StringsVersion(5)),
		ext.Lists(ext.ListsVersion(3)),
		ext.Math(ext.MathVersion(3)),
		ext.Encoders(ext.EncodersVersion(1)),
		ext.Bindings(ext.BindingsVersion(1)),
		ext.Sets(ext.SetsVersion(0)),
		ext.TwoVarComprehensions(ext.TwoVarComprehensionsVersion(0)),
		ext.Protos(ext.ProtosVersion(0)),
		cel.OptionalTypes(),
		ext.Regex(ext.RegexVersion(0)),
	}
	for _, fn := range e.libraryFunctions() {
		e.charged[fn.name] = true
		opts = append(opts, fn.opt)
	}

	base, err := cel.NewEnv(opts...)
	if err != nil {
		return nil, fmt.Errorf("celEnv 1: %w", err)
	}
	for _, m := range base.Macros() {
		e.macros[m.Function()] = true
	}
	e.base = base
	e.adapter = isoReg
	return e, nil
}

// CostLimit returns the runtime CEL cost ceiling for this environment.
func (e *Env) CostLimit() uint64 { return e.limit }

// Population returns the target entity activations for `lint` over `checked` file paths.
func (e *Env) Population(t Target, checked []string) ([]EntityActivation, error) {
	return e.newSide.population(t, checked)
}

// Pairs returns the semantically aligned `(old, new)` entity activations for `breaking`.
func (e *Env) Pairs(t Target, oldChecked, newChecked []string) ([]EntityActivation, error) {
	if e.oldSide == nil {
		return nil, fmt.Errorf("%w: breaking environment requires a non-nil old schema", ErrBaseline)
	}
	return alignPairs(t, e.oldSide, e.newSide, oldChecked, newChecked)
}

// CompiledRule holds the compiled CEL predicate, optional dynamic message expression,
// optional deterministic quick-fix expression, and validated `params.<name>` bindings for a rule.
type CompiledRule struct {
	Rule       *ResolvedRule
	env        *Env
	predPrg    cel.Program
	msgPrg     cel.Program
	fixPrg     cel.Program
	paramBinds map[string]any // `"params.<name>"` -> validated CEL native value
}

// CompileRule compiles `r` (including its ruleset scope functions, `params.<name>` static types,
// boolean `cel` predicate, optional dynamic `message.cel`, and optional `fix.replacement_cel`).
func (e *Env) CompileRule(r *ResolvedRule) (*CompiledRule, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: nil rule", ErrCompile)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !ProvidesEnvironment(r.CELEnv) {
		return nil, fmt.Errorf("%w: %s: unsupported celEnv %d", ErrCompile, r.QualifiedID(), r.CELEnv)
	}
	if r.Kind == KindBreaking && e.oldSide == nil {
		return nil, fmt.Errorf("%w: %s: breaking rule requires a baseline schema", ErrCompile, r.QualifiedID())
	}
	if r.Fix != nil {
		if r.Kind != KindLint {
			return nil, fmt.Errorf("%w: %s: fix is supported only on lint rules", ErrCompile, r.QualifiedID())
		}
		if r.Target == TargetSet {
			return nil, fmt.Errorf("%w: %s: fix is not supported on unlocated target %q", ErrCompile, r.QualifiedID(), r.Target)
		}
	}

	scopeOpts, err := e.compileScopeOnce(r.Scope)
	if err != nil {
		return nil, err
	}

	targetOpts, err := targetBindingOptions(r.Kind, r.Target)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrCompile, r.QualifiedID(), err)
	}

	paramBinds := make(map[string]any, len(r.ParamDefs))
	paramOpts := make([]cel.EnvOption, 0, len(r.ParamDefs))
	for _, pd := range r.ParamDefs {
		pt, err := celTypeOf(pd.ParsedType)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: param %s: %v", ErrCompile, r.QualifiedID(), pd.Name, err)
		}
		val, ok := r.ParamValues[pd.Name]
		if !ok {
			val, err = ParamValueToCEL(pd.ParsedType, pd.Default)
			if err != nil {
				return nil, fmt.Errorf("%w: %s: param %s default: %v", ErrCompile, r.QualifiedID(), pd.Name, err)
			}
		}
		qualName := BindParams + "." + pd.Name
		paramBinds[qualName] = val
		paramOpts = append(paramOpts, cel.Variable(qualName, pt))
	}

	allOpts := make([]cel.EnvOption, 0, len(scopeOpts)+len(targetOpts)+len(paramOpts))
	allOpts = append(allOpts, scopeOpts...)
	allOpts = append(allOpts, targetOpts...)
	allOpts = append(allOpts, paramOpts...)

	ruleEnv, err := e.base.Extend(allOpts...)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrCompile, r.QualifiedID(), err)
	}

	predAST, iss := ruleEnv.Compile(r.CEL)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrCompile, r.QualifiedID(), iss.Err())
	}
	if !predAST.OutputType().IsExactType(cel.BoolType) {
		return nil, fmt.Errorf("%w: %s: rule cel expression must return bool, got %s", ErrCompile, r.QualifiedID(), predAST.OutputType())
	}
	predPrg, err := ruleEnv.Program(predAST, cel.CostLimit(e.limit), cel.CostTracking(costTracker{e}), cel.EvalOptions(cel.OptOptimize))
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrCompile, r.QualifiedID(), err)
	}

	cr := &CompiledRule{
		Rule:       r,
		env:        e,
		predPrg:    predPrg,
		paramBinds: paramBinds,
	}

	if r.Message.CEL != "" {
		msgAST, mIss := ruleEnv.Compile(r.Message.CEL)
		if mIss != nil && mIss.Err() != nil {
			return nil, fmt.Errorf("%w: %s: message.cel: %v", ErrCompile, r.QualifiedID(), mIss.Err())
		}
		if !msgAST.OutputType().IsExactType(cel.StringType) {
			return nil, fmt.Errorf("%w: %s: message.cel must return string, got %s", ErrCompile, r.QualifiedID(), msgAST.OutputType())
		}
		msgPrg, mErr := ruleEnv.Program(msgAST, cel.CostLimit(e.limit), cel.CostTracking(costTracker{e}), cel.EvalOptions(cel.OptOptimize))
		if mErr != nil {
			return nil, fmt.Errorf("%w: %s: message.cel: %v", ErrCompile, r.QualifiedID(), mErr)
		}
		cr.msgPrg = msgPrg
	}

	if r.Fix != nil {
		fixAST, fIss := ruleEnv.Compile(r.Fix.ReplacementCEL)
		if fIss != nil && fIss.Err() != nil {
			return nil, fmt.Errorf("%w: %s: fix.replacement_cel: %v", ErrCompile, r.QualifiedID(), fIss.Err())
		}
		if !fixAST.OutputType().IsExactType(cel.StringType) {
			return nil, fmt.Errorf("%w: %s: fix.replacement_cel must return string, got %s", ErrCompile, r.QualifiedID(), fixAST.OutputType())
		}
		fixPrg, fErr := ruleEnv.Program(fixAST, cel.CostLimit(e.limit), cel.CostTracking(costTracker{e}), cel.EvalOptions(cel.OptOptimize))
		if fErr != nil {
			return nil, fmt.Errorf("%w: %s: fix.replacement_cel: %v", ErrCompile, r.QualifiedID(), fErr)
		}
		cr.fixPrg = fixPrg
	}

	return cr, nil
}

// EvalResult holds the outcome of evaluating one `CompiledRule` on one `EntityActivation`.
type EvalResult struct {
	Passed      bool
	Message     string
	HasFix      bool
	Replacement string
}

// Eval evaluates `cr` against `act` under `Env`'s runtime cost limit (`REQ-rule-params-and-fixes`).
func (cr *CompiledRule) Eval(act EntityActivation) (EvalResult, error) {
	cr.env.mu.Lock()
	defer cr.env.mu.Unlock()
	vars := make(map[string]any, len(act.Vars)+len(cr.paramBinds))
	for k, v := range act.Vars {
		vars[k] = v
	}
	for k, v := range cr.paramBinds {
		vars[k] = v
	}

	out, _, err := cr.predPrg.Eval(vars)
	if err != nil {
		return EvalResult{}, wrapCELEvalError(cr.Rule.QualifiedID(), err)
	}
	b, ok := out.Value().(bool)
	if !ok {
		return EvalResult{}, fmt.Errorf("%w: %s: expected bool result, got %s", ErrEval, cr.Rule.QualifiedID(), out.Type().TypeName())
	}
	if b {
		return EvalResult{Passed: true}, nil
	}

	msg := cr.Rule.Message.Text
	if cr.msgPrg != nil {
		mOut, _, mErr := cr.msgPrg.Eval(vars)
		if mErr != nil {
			return EvalResult{}, wrapCELEvalError(cr.Rule.QualifiedID()+" message.cel", mErr)
		}
		s, ok := mOut.Value().(string)
		if !ok {
			return EvalResult{}, fmt.Errorf("%w: %s: message.cel yielded %s, want string", ErrEval, cr.Rule.QualifiedID(), mOut.Type().TypeName())
		}
		s = strings.TrimSpace(s)
		if s == "" || strings.ContainsAny(s, "\r\n") {
			return EvalResult{}, fmt.Errorf("%w: %s: message.cel must produce a non-empty single-line string, got %q", ErrEval, cr.Rule.QualifiedID(), s)
		}
		msg = s
	}

	res := EvalResult{Passed: false, Message: msg}
	if cr.fixPrg != nil {
		fOut, _, fErr := cr.fixPrg.Eval(vars)
		if fErr != nil {
			return EvalResult{}, wrapCELEvalError(cr.Rule.QualifiedID()+" fix.replacement_cel", fErr)
		}
		rep, ok := fOut.Value().(string)
		if !ok {
			return EvalResult{}, fmt.Errorf("%w: %s: fix.replacement_cel yielded %s, want string", ErrEval, cr.Rule.QualifiedID(), fOut.Type().TypeName())
		}
		res.HasFix = true
		res.Replacement = rep
	}
	return res, nil
}

func wrapCELEvalError(where string, err error) error {
	if s, ok := strings.CutPrefix(err.Error(), "internal error: "); ok {
		return fmt.Errorf("%w: %s: expression reached an unsupported value (%s)", ErrEval, where, s)
	}
	return fmt.Errorf("%w: %s: %v", ErrEval, where, err)
}

// CompiledFileExpr is a cost-bounded `celEnv: 1` expression compiled over `target: file`
// (`file` bound as `google.protobuf.FileDescriptorProto`), used by `generate.overrides` (`REQ-codegen-overrides`).
type CompiledFileExpr struct {
	env        *Env
	prg        cel.Program
	outputType *cel.Type
	scalarType *cel.Type
}

// ParseFileExpr checks pure CEL syntax of `expr` without resolving schema-dependent references.
func (e *Env) ParseFileExpr(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return fmt.Errorf("%w: empty cel expression", ErrCompile)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, iss := e.base.Parse(expr); iss != nil && iss.Err() != nil {
		return fmt.Errorf("%w: %v", ErrCompile, iss.Err())
	}
	return nil
}

// CompileFileExpr compiles `expr` in `celEnv: 1` over `target: file` under `e`'s runtime cost ceiling,
// admitting scalar return types (`bool`, `int`, `uint`, `double`, `string`, `bytes`, `dyn`) or
// `optional_type(<scalar>)` (`REQ-codegen-overrides`).
func (e *Env) CompileFileExpr(expr string) (*CompiledFileExpr, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, fmt.Errorf("%w: empty cel expression", ErrCompile)
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	targetOpts, err := targetBindingOptions(KindLint, TargetFile)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCompile, err)
	}
	fileEnv, err := e.base.Extend(targetOpts...)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCompile, err)
	}
	ast, iss := fileEnv.Compile(expr)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("%w: %v", ErrCompile, iss.Err())
	}
	outType := ast.OutputType()
	scalarType := outType
	if outType.Kind() == cel.OpaqueKind && outType.TypeName() == "optional_type" && len(outType.Parameters()) == 1 {
		scalarType = outType.Parameters()[0]
	}
	if !isAllowedOverrideScalarCELType(scalarType) {
		return nil, fmt.Errorf("%w: cel override expression must return a scalar or optional scalar, got %s", ErrCompile, outType)
	}
	prg, err := fileEnv.Program(ast, cel.CostLimit(e.limit), cel.CostTracking(costTracker{e}), cel.EvalOptions(cel.OptOptimize))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCompile, err)
	}
	return &CompiledFileExpr{
		env:        e,
		prg:        prg,
		outputType: outType,
		scalarType: scalarType,
	}, nil
}

func isAllowedOverrideScalarCELType(t *cel.Type) bool {
	if t == nil {
		return false
	}
	if t.IsExactType(cel.DynType) || t.Kind() == cel.TypeParamKind {
		return true
	}
	return t.IsExactType(cel.BoolType) ||
		t.IsExactType(cel.IntType) ||
		t.IsExactType(cel.UintType) ||
		t.IsExactType(cel.DoubleType) ||
		t.IsExactType(cel.StringType) ||
		t.IsExactType(cel.BytesType)
}

// CheckOptionKind verifies at compile time that `cf`'s static output type is compatible with a
// target file option of `kind`.
func (cf *CompiledFileExpr) CheckOptionKind(kind protoreflect.Kind) error {
	st := cf.scalarType
	if st.IsExactType(cel.DynType) || st.Kind() == cel.TypeParamKind {
		return nil
	}
	ok := false
	switch kind {
	case protoreflect.StringKind:
		ok = st.IsExactType(cel.StringType)
	case protoreflect.BytesKind:
		ok = st.IsExactType(cel.BytesType) || st.IsExactType(cel.StringType)
	case protoreflect.BoolKind:
		ok = st.IsExactType(cel.BoolType)
	case protoreflect.EnumKind:
		ok = st.IsExactType(cel.StringType) || st.IsExactType(cel.IntType)
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		ok = st.IsExactType(cel.IntType)
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind,
		protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		ok = st.IsExactType(cel.UintType) || st.IsExactType(cel.IntType)
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		ok = st.IsExactType(cel.DoubleType)
	}
	if !ok {
		return fmt.Errorf("%w: cel expression returns %s, incompatible with %s option", ErrCompile, cf.outputType, kind)
	}
	return nil
}

// Eval evaluates `cf` against `act` under `Env`'s runtime cost ceiling, returning `(val, true, nil)`
// for a concrete scalar value or `(nil, false, nil)` when `optional.none()` skips setting the option.
func (cf *CompiledFileExpr) Eval(act EntityActivation) (any, bool, error) {
	cf.env.mu.Lock()
	defer cf.env.mu.Unlock()

	out, _, err := cf.prg.Eval(act.Vars)
	if err != nil {
		return nil, false, wrapCELEvalError("cel", err)
	}
	if opt, isOpt := out.(*types.Optional); isOpt {
		if !opt.HasValue() {
			return nil, false, nil
		}
		out = opt.GetValue()
	}
	if out == types.NullValue {
		return nil, false, fmt.Errorf("%w: cel expression evaluated to null (use optional.none() to skip)", ErrEval)
	}
	switch v := out.(type) {
	case types.Bool:
		return bool(v), true, nil
	case types.Int:
		return int64(v), true, nil
	case types.Uint:
		return uint64(v), true, nil
	case types.Double:
		return float64(v), true, nil
	case types.String:
		return string(v), true, nil
	case types.Bytes:
		return slices.Clone([]byte(v)), true, nil
	default:
		return nil, false, fmt.Errorf("%w: unsupported cel result type %s", ErrEval, out.Type().TypeName())
	}
}

func targetBindingOptions(kind Kind, target Target) ([]cel.EnvOption, error) {
	nullable := types.NewNullableType
	switch kind {
	case KindLint:
		switch target {
		case TargetSet:
			return []cel.EnvOption{cel.Variable(BindFiles, filesCELTyp)}, nil
		case TargetPackage:
			return []cel.EnvOption{cel.Variable(BindPackage, cel.StringType), cel.Variable(BindFiles, filesCELTyp)}, nil
		case TargetFile:
			return []cel.EnvOption{cel.Variable(BindFile, fileCELType)}, nil
		default:
			et := entityCELType(target)
			if et == nil {
				return nil, fmt.Errorf("unknown target %q", target)
			}
			return []cel.EnvOption{cel.Variable(EntityBinding(target), et), cel.Variable(BindFile, fileCELType)}, nil
		}
	case KindBreaking:
		switch target {
		case TargetSet:
			return []cel.EnvOption{cel.Variable(BindOldFiles, filesCELTyp), cel.Variable(BindNewFiles, filesCELTyp)}, nil
		case TargetPackage:
			return []cel.EnvOption{
				cel.Variable(BindOldPkg, nullable(cel.StringType)),
				cel.Variable(BindNewPkg, nullable(cel.StringType)),
				cel.Variable(BindOldFiles, nullable(filesCELTyp)),
				cel.Variable(BindNewFiles, nullable(filesCELTyp)),
			}, nil
		case TargetFile:
			return []cel.EnvOption{
				cel.Variable(BindOld, nullable(fileCELType)),
				cel.Variable(BindNew, nullable(fileCELType)),
			}, nil
		default:
			et := entityCELType(target)
			if et == nil {
				return nil, fmt.Errorf("unknown target %q", target)
			}
			return []cel.EnvOption{
				cel.Variable(BindOld, nullable(et)),
				cel.Variable(BindNew, nullable(et)),
				cel.Variable(BindOldFile, nullable(fileCELType)),
				cel.Variable(BindNewFile, nullable(fileCELType)),
			}, nil
		}
	default:
		return nil, fmt.Errorf("unknown rule kind %q", kind)
	}
}

// --- Non-recursive Ruleset Scope & User Function Compilation ---

func (e *Env) compileScopeOnce(sc *RulesetScope) ([]cel.EnvOption, error) {
	if sc == nil {
		return nil, nil
	}
	if cached, exists := e.scopes[sc]; exists {
		if cached.busy {
			return nil, fmt.Errorf("%w: %s: cyclic ruleset scope compilation", ErrCompile, sc.Label)
		}
		return cached.opts, cached.err
	}
	cs := &compiledScope{busy: true}
	e.scopes[sc] = cs
	cs.opts, cs.err = e.compileScopeImpl(sc)
	cs.busy = false
	return cs.opts, cs.err
}

func (e *Env) compileScopeImpl(sc *RulesetScope) ([]cel.EnvOption, error) {
	aliases := make([]string, 0, len(sc.Imported))
	for a := range sc.Imported {
		if IsReservedAlias(a) {
			return nil, fmt.Errorf("%w: %s: import alias %q is a reserved celEnv: 1 binding name", ErrCompile, sc.Label, a)
		}
		aliases = append(aliases, a)
	}
	sort.Strings(aliases)

	var lent []cel.EnvOption
	for _, alias := range aliases {
		impScope := sc.Imported[alias]
		if _, err := e.compileScopeOnce(impScope); err != nil {
			return nil, err
		}
		for _, fn := range impScope.Functions {
			uf := e.functions[funcKey{scope: impScope, name: fn.Name}]
			lent = append(lent, e.declareUserFunction(alias+"."+fn.Name, uf))
		}
	}

	orderedFns, err := e.topologicalFunctionOrder(sc)
	if err != nil {
		return nil, err
	}
	var opts []cel.EnvOption
	opts = append(opts, lent...)
	for _, fn := range orderedFns {
		uf, err := e.compileUserFunction(sc, fn, lent)
		if err != nil {
			return nil, err
		}
		opts = append(opts, e.declareUserFunction(fn.Name, uf))
	}
	return opts, nil
}

func (e *Env) topologicalFunctionOrder(sc *RulesetScope) ([]ScopeFunction, error) {
	own := make(map[string]ScopeFunction, len(sc.Functions))
	for _, fn := range sc.Functions {
		own[fn.Name] = fn
	}
	calls := make(map[string][]string, len(sc.Functions))
	for _, fn := range sc.Functions {
		parsed, iss := e.base.Parse(fn.CEL)
		if iss != nil && iss.Err() != nil {
			return nil, fmt.Errorf("%w: %s (%s): function %s: %v", ErrCompile, sc.Label, fn.File, fn.Name, iss.Err())
		}
		seen := make(map[string]bool)
		celast.PreOrderVisit(parsed.NativeRep().Expr(), celast.NewExprVisitor(func(ex celast.Expr) {
			if ex.Kind() != celast.CallKind {
				return
			}
			c := ex.AsCall()
			name := c.FunctionName()
			if _, isOwn := own[name]; isOwn && !seen[name] && !c.IsMemberFunction() {
				seen[name] = true
				calls[fn.Name] = append(calls[fn.Name], name)
			}
		}))
	}

	const (
		stateUnvisited = iota
		stateOnPath
		stateDone
	)
	state := make(map[string]int, len(sc.Functions))
	var pathStack []string
	var order []ScopeFunction

	var visit func(name string) error
	visit = func(name string) error {
		switch state[name] {
		case stateDone:
			return nil
		case stateOnPath:
			start := slices.Index(pathStack, name)
			cycle := append(slices.Clone(pathStack[start:]), name)
			return fmt.Errorf("%w: %s: recursive function cycle is forbidden: %s",
				ErrCompile, sc.Label, strings.Join(cycle, " -> "))
		}
		state[name] = stateOnPath
		pathStack = append(pathStack, name)
		for _, callee := range calls[name] {
			if err := visit(callee); err != nil {
				return err
			}
		}
		pathStack = pathStack[:len(pathStack)-1]
		state[name] = stateDone
		order = append(order, own[name])
		return nil
	}
	for _, fn := range sc.Functions {
		if err := visit(fn.Name); err != nil {
			return nil, err
		}
	}
	return order, nil
}

func (e *Env) compileUserFunction(sc *RulesetScope, fn ScopeFunction, lent []cel.EnvOption) (*userFunction, error) {
	key := funcKey{scope: sc, name: fn.Name}
	if uf, exists := e.functions[key]; exists {
		return uf, nil
	}
	where := sc.Label
	if fn.File != "" {
		where += " (" + fn.File + ")"
	}
	if e.base.HasFunction(fn.Name) || e.macros[fn.Name] {
		return nil, fmt.Errorf("%w: %s: function %s shadows a built-in celEnv: 1 function or macro", ErrCompile, where, fn.Name)
	}
	uf := &userFunction{
		name:     fn.Name,
		overload: fmt.Sprintf("%s.%s#%d", sc.Label, fn.Name, len(e.functions)),
	}
	var opts []cel.EnvOption
	for _, p := range fn.Params {
		pt, err := celTypeOf(p.ParsedType)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: function %s param %s: %v", ErrCompile, where, fn.Name, p.Name, err)
		}
		uf.params = append(uf.params, p.Name)
		uf.ptypes = append(uf.ptypes, pt)
		opts = append(opts, cel.Variable(p.Name, pt))
	}
	ret, err := celTypeOf(fn.ParsedReturns)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: function %s return type: %v", ErrCompile, where, fn.Name, err)
	}
	uf.ret = ret
	opts = append(opts, lent...)
	for _, prev := range sc.Functions {
		if compiledPrev, ok := e.functions[funcKey{scope: sc, name: prev.Name}]; ok {
			opts = append(opts, e.declareUserFunction(compiledPrev.name, compiledPrev))
		}
	}
	fnEnv, err := e.base.Extend(opts...)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: function %s: %v", ErrCompile, where, fn.Name, err)
	}
	ast, iss := fnEnv.Compile(fn.CEL)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("%w: %s: function %s: %v", ErrCompile, where, fn.Name, iss.Err())
	}
	if !admitsCELType(ret, ast.OutputType()) {
		return nil, fmt.Errorf("%w: %s: function %s body returns %s, declared %s", ErrCompile, where, fn.Name, ast.OutputType(), fn.ParsedReturns)
	}
	prg, err := fnEnv.Program(ast, cel.CostLimit(e.limit), cel.CostTracking(costTracker{e}), cel.EvalOptions(cel.OptOptimize))
	if err != nil {
		return nil, fmt.Errorf("%w: %s: function %s: %v", ErrCompile, where, fn.Name, err)
	}
	uf.prg = prg
	e.functions[key] = uf
	return uf, nil
}

func (e *Env) declareUserFunction(name string, uf *userFunction) cel.EnvOption {
	id := name + "#" + uf.overload
	e.byOverload[id] = uf
	return cel.Function(name, cel.Overload(id, uf.ptypes, uf.ret, cel.FunctionBinding(func(args ...ref.Val) ref.Val {
		vars := make(map[string]any, len(uf.params))
		for i, p := range uf.params {
			vars[p] = args[i]
		}
		uf.lastCost.Store(0)
		out, details, err := uf.prg.Eval(vars)
		if details != nil && details.ActualCost() != nil {
			uf.lastCost.Store(*details.ActualCost())
		}
		if err != nil {
			var cancelled interpreter.EvalCancelledError
			if errors.As(err, &cancelled) {
				panic(cancelled)
			}
			return types.NewErr("function %s: %v", uf.name, err)
		}
		if off := conformsRuntimeType(uf.ret, out); off != nil {
			return types.NewErr("function %s: body yielded %s, expected %s", uf.name, off.val.Type(), off.want)
		}
		return out
	})))
}

func admitsCELType(declared, got *cel.Type) bool {
	if declared.IsExactType(cel.DynType) || got.IsExactType(cel.DynType) {
		return true
	}
	if got.IsExactType(cel.NullType) && declared.IsAssignableType(cel.NullType) {
		return true
	}
	if declared.Kind() != got.Kind() || declared.TypeName() != got.TypeName() || len(declared.Parameters()) != len(got.Parameters()) {
		return false
	}
	for i, p := range declared.Parameters() {
		if !admitsCELType(p, got.Parameters()[i]) {
			return false
		}
	}
	return true
}

type typeMismatch struct {
	val  ref.Val
	want *cel.Type
}

func conformsRuntimeType(t *cel.Type, v ref.Val) *typeMismatch {
	if t.IsExactType(cel.DynType) {
		return nil
	}
	switch t.Kind() {
	case cel.ListKind:
		l, ok := v.(traits.Lister)
		if !ok {
			return &typeMismatch{v, t}
		}
		for it := l.Iterator(); it.HasNext() == types.True; {
			if off := conformsRuntimeType(t.Parameters()[0], it.Next()); off != nil {
				return off
			}
		}
	case cel.MapKind:
		m, ok := v.(traits.Mapper)
		if !ok {
			return &typeMismatch{v, t}
		}
		for it := m.Iterator(); it.HasNext() == types.True; {
			k := it.Next()
			if off := conformsRuntimeType(t.Parameters()[0], k); off != nil {
				return off
			}
			if off := conformsRuntimeType(t.Parameters()[1], m.Get(k)); off != nil {
				return off
			}
		}
	default:
		if !t.IsAssignableRuntimeType(v) {
			return &typeMismatch{v, t}
		}
	}
	return nil
}

// --- Cost Tracker ---

type costTracker struct{ env *Env }

func (c costTracker) CallCost(function, overloadID string, args []ref.Val, result ref.Val) *uint64 {
	if uf, ok := c.env.byOverload[overloadID]; ok {
		cost := uf.lastCost.Load()
		return &cost
	}
	if !c.env.charged[function] {
		return nil
	}
	cost := 1 + valSize(result)
	switch function {
	case "resolve", "fileByName":
		cost += uint64(c.env.newSide.size)
	case "features":
		cost += uint64(len(c.env.featureExts))
	case "unique":
		for _, a := range args {
			cost += valExtent(a)
		}
	case "packageCycles", "messages", "enums", "extensions", "services", "references", "imports", "visible":
		for _, a := range args {
			cost += c.walkedCost(a)
		}
	}
	return &cost
}

func valSize(v ref.Val) uint64 {
	if s, ok := v.(traits.Sizer); ok {
		if n := int64(s.Size().(types.Int)); n > 0 {
			return uint64(n)
		}
	}
	return 1
}

func valExtent(v ref.Val) uint64 {
	switch x := v.Value().(type) {
	case string:
		return 1 + uint64(len(x))
	case []byte:
		return 1 + uint64(len(x))
	case proto.Message:
		return 1 + uint64(proto.Size(x))
	}
	switch c := v.(type) {
	case traits.Mapper:
		var n uint64 = 1
		for it := c.Iterator(); it.HasNext() == types.True; {
			k := it.Next()
			n += valExtent(k) + valExtent(c.Get(k))
		}
		return n
	case traits.Lister:
		var n uint64 = 1
		for it := c.Iterator(); it.HasNext() == types.True; {
			n += valExtent(it.Next())
		}
		return n
	}
	return 1
}

func (c costTracker) walkedCost(v ref.Val) uint64 {
	if l, ok := v.(traits.Lister); ok {
		var n uint64
		for it := l.Iterator(); it.HasNext() == types.True; {
			n += c.walkedCost(it.Next()) + 1
		}
		return n
	}
	en, _ := c.env.lookupEntityArg(v)
	if en == nil {
		return 0
	}
	if en.isFile() {
		return uint64(en.file.decls + en.file.fd.Imports().Len())
	}
	return uint64(en.decls)
}

// --- Pure Library Functions (`celEnv: 1`) ---

func (e *Env) lookupEntityArg(v ref.Val) (*declEntry, ref.Val) {
	if v == types.NullValue {
		return nil, types.NullValue
	}
	msg, ok := v.Value().(proto.Message)
	if !ok {
		return nil, types.NewErr("%s is not a descriptor proto", v.Type().TypeName())
	}
	if en := e.newSide.byMsg[msg]; en != nil {
		return en, nil
	}
	if e.oldSide != nil {
		if en := e.oldSide.byMsg[msg]; en != nil {
			return en, nil
		}
	}
	return nil, types.NewErr("%s is not a declaration of the compiled schema", msg.ProtoReflect().Descriptor().FullName())
}

func (e *Env) toCELVal(m proto.Message) ref.Val {
	if m == nil {
		return types.NullValue
	}
	return e.adapter.NativeToValue(m)
}

func unaryOverload(name string, paramTypes []*cel.Type, ret *cel.Type, fn func(ref.Val) ref.Val) cel.EnvOption {
	opts := make([]cel.FunctionOpt, 0, len(paramTypes)+1)
	opts = append(opts, cel.Overload(name+"_null", []*cel.Type{cel.NullType}, cel.NullType, cel.UnaryBinding(fn)))
	repl := strings.NewReplacer(".", "_", "(", "_", ")", "", ",", "_", " ", "")
	for _, t := range paramTypes {
		id := name + "_" + repl.Replace(t.String())
		opts = append(opts, cel.Overload(id, []*cel.Type{t}, ret, cel.UnaryBinding(fn)))
	}
	return cel.Function(name, opts...)
}

func (e *Env) libraryFunctions() []libFunction {
	strList := cel.ListType(cel.StringType)
	dynList := cel.ListType(cel.DynType)
	strDynMap := cel.MapType(cel.StringType, cel.DynType)
	fileOnly := []*cel.Type{fileCELType}
	walkable := []*cel.Type{fileCELType, filesCELTyp, msgCELType}

	entityFn := func(name string, params []*cel.Type, ret *cel.Type, fn func(*declEntry) ref.Val) libFunction {
		return libFunction{name: name, opt: unaryOverload(name, params, ret, func(v ref.Val) ref.Val {
			en, out := e.lookupEntityArg(v)
			if en == nil {
				return out
			}
			return fn(en)
		})}
	}
	walkFn := func(name string, k declWalkKind) libFunction {
		return libFunction{name: name, opt: unaryOverload(name, walkable, dynList, func(v ref.Val) ref.Val {
			return e.walkDeclarations(v, k)
		})}
	}
	strFn := func(name string, fn func(string) ref.Val) libFunction {
		return libFunction{name: name, opt: cel.Function(name, cel.Overload(name+"_string", []*cel.Type{cel.StringType}, cel.DynType, cel.UnaryBinding(func(v ref.Val) ref.Val {
			return fn(string(v.(types.String)))
		})))}
	}

	return []libFunction{
		entityFn("comments", descriptorCELTypes, strDynMap, e.evalComments),
		entityFn("parent", descriptorCELTypes, cel.DynType, func(en *declEntry) ref.Val {
			if en.isFile() {
				return types.NullValue
			}
			return e.toCELVal(en.side.entryOf(en.desc.Parent()).msg)
		}),
		entityFn("file", descriptorCELTypes, fileCELType, func(en *declEntry) ref.Val {
			return e.toCELVal(en.file.msg)
		}),
		entityFn("fullName", descriptorCELTypes, cel.StringType, func(en *declEntry) ref.Val {
			if en.isFile() {
				return types.String(en.file.fd.Path())
			}
			return types.String(en.desc.FullName())
		}),
		walkFn("messages", walkMessages),
		walkFn("enums", walkEnums),
		walkFn("extensions", walkExtensions),
		walkFn("services", walkServices),
		strFn("resolve", func(name string) ref.Val {
			if en := e.newSide.byName[protoreflect.FullName(strings.TrimPrefix(name, "."))]; en != nil && !isSyntheticDesc(en.desc) {
				return e.toCELVal(en.msg)
			}
			return types.NullValue
		}),
		strFn("fileByName", func(p string) ref.Val {
			if f := e.newSide.byPath[p]; f != nil {
				return e.toCELVal(f.msg)
			}
			return types.NullValue
		}),
		entityFn("imports", fileOnly, filesCELTyp, func(en *declEntry) ref.Val {
			return e.fileProtoList(en.file.directImports())
		}),
		entityFn("visible", fileOnly, filesCELTyp, func(en *declEntry) ref.Val {
			return e.fileProtoList(en.file.visibleImports())
		}),
		entityFn("references", fileOnly, strList, func(en *declEntry) ref.Val {
			return e.adapter.NativeToValue(en.file.referencedFullNames())
		}),
		entityFn("features", descriptorCELTypes, featCELType, e.evalFeatures),
		entityFn("syntax", fileOnly, cel.StringType, func(en *declEntry) ref.Val {
			return types.String(declaredFileSyntax(en.file))
		}),
		entityFn("dir", fileOnly, cel.StringType, func(en *declEntry) ref.Val {
			d := path.Dir(en.file.fd.Path())
			if d == "." {
				d = ""
			}
			return types.String(d)
		}),
		{name: "unique", opt: cel.Function("unique", cel.Overload("unique_list", []*cel.Type{dynList}, dynList, cel.UnaryBinding(func(v ref.Val) ref.Val {
			return e.evalUnique(v)
		})))},
		entityFn("options", descriptorCELTypes, strDynMap, e.evalOptions),
		{name: "words", opt: cel.Function("words", cel.Overload("words_string", []*cel.Type{cel.StringType}, strList, cel.UnaryBinding(func(v ref.Val) ref.Val {
			return e.adapter.NativeToValue(Words(string(v.(types.String))))
		})))},
		{name: "case", opt: cel.Function("case", cel.Overload("case_string_string", []*cel.Type{cel.StringType, cel.StringType}, cel.StringType, cel.BinaryBinding(func(name, style ref.Val) ref.Val {
			out, ok := Case(string(name.(types.String)), string(style.(types.String)))
			if !ok {
				return types.NewErr("case: %q is not a valid style (pascal, camel, snake, upper-snake)", style.(types.String))
			}
			return types.String(out)
		})))},
		{name: "packageCycles", opt: cel.Function("packageCycles", cel.Overload("packageCycles_list", []*cel.Type{filesCELTyp}, cel.ListType(strList), cel.UnaryBinding(func(v ref.Val) ref.Val {
			fs, errVal := e.extractFileEntries(v)
			if errVal != nil {
				return errVal
			}
			cycles := findPackageCycles(fs)
			out := make([]any, len(cycles))
			for i, c := range cycles {
				out[i] = c
			}
			return e.adapter.NativeToValue(out)
		})))},
	}
}

func isMapEntryDesc(d protoreflect.Descriptor) bool {
	md, ok := d.(protoreflect.MessageDescriptor)
	return ok && md.IsMapEntry()
}

func isSyntheticDesc(d protoreflect.Descriptor) bool {
	if isMapEntryDesc(d) {
		return true
	}
	od, ok := d.(protoreflect.OneofDescriptor)
	return ok && od.IsSynthetic()
}

type declWalkKind int

const (
	walkMessages declWalkKind = iota
	walkEnums
	walkExtensions
	walkServices
)

func (e *Env) walkDeclarations(v ref.Val, k declWalkKind) ref.Val {
	if v == types.NullValue {
		return types.NullValue
	}
	out := []any{}
	if _, isList := v.(traits.Lister); isList {
		fs, errVal := e.extractFileEntries(v)
		if errVal != nil {
			return errVal
		}
		for _, f := range fs {
			for _, m := range f.declEntry.declsUnder(k) {
				out = append(out, m)
			}
		}
	} else {
		en, errVal := e.lookupEntityArg(v)
		if en == nil {
			return errVal
		}
		for _, m := range en.declsUnder(k) {
			out = append(out, m)
		}
	}
	return e.adapter.NativeToValue(out)
}

func (en *declEntry) declsUnder(kind declWalkKind) []proto.Message {
	out := []proto.Message{}
	add := func(d protoreflect.Descriptor) {
		out = append(out, en.side.entryOf(d).msg)
	}
	addScopeChildren := func(scope protoreflect.Descriptor) {
		type hasEnumsExts interface {
			Enums() protoreflect.EnumDescriptors
			Extensions() protoreflect.ExtensionDescriptors
		}
		s := scope.(hasEnumsExts)
		switch kind {
		case walkEnums:
			for i := 0; i < s.Enums().Len(); i++ {
				add(s.Enums().Get(i))
			}
		case walkExtensions:
			for i := 0; i < s.Extensions().Len(); i++ {
				add(s.Extensions().Get(i))
			}
		case walkServices:
			if fd, ok := scope.(protoreflect.FileDescriptor); ok {
				for i := 0; i < fd.Services().Len(); i++ {
					add(fd.Services().Get(i))
				}
			}
		}
	}
	var walkMsgs func(ms protoreflect.MessageDescriptors)
	walkMsgs = func(ms protoreflect.MessageDescriptors) {
		for i := 0; i < ms.Len(); i++ {
			m := ms.Get(i)
			if m.IsMapEntry() {
				continue
			}
			if kind == walkMessages {
				add(m)
			}
			addScopeChildren(m)
			walkMsgs(m.Messages())
		}
	}
	switch d := en.desc.(type) {
	case protoreflect.FileDescriptor:
		addScopeChildren(d)
		walkMsgs(d.Messages())
	case protoreflect.MessageDescriptor:
		addScopeChildren(d)
		walkMsgs(d.Messages())
	}
	return out
}

func (e *Env) extractFileEntries(v ref.Val) ([]*fileEntry, ref.Val) {
	lister, ok := v.(traits.Lister)
	if !ok {
		return nil, types.NewErr("%s is not a list of files", v.Type().TypeName())
	}
	out := []*fileEntry{}
	for it := lister.Iterator(); it.HasNext() == types.True; {
		en, errVal := e.lookupEntityArg(it.Next())
		if en == nil {
			return nil, types.NewErr("file list contains invalid element (%s)", errVal.Type().TypeName())
		}
		if !en.isFile() {
			return nil, types.NewErr("%s is not a file descriptor", en.desc.FullName())
		}
		out = append(out, en.file)
	}
	return out, nil
}

func (e *Env) fileProtoList(fs []*fileEntry) ref.Val {
	out := make([]any, len(fs))
	for i, f := range fs {
		out[i] = f.msg
	}
	return e.adapter.NativeToValue(out)
}

func (e *Env) evalComments(en *declEntry) ref.Val {
	loc := en.file.fd.SourceLocations().ByDescriptor(en.desc)
	detached := loc.LeadingDetachedComments
	if detached == nil {
		detached = []string{}
	}
	return e.adapter.NativeToValue(map[string]any{
		"leading":  loc.LeadingComments,
		"trailing": loc.TrailingComments,
		"detached": detached,
	})
}

func (f *fileEntry) directImports() []*fileEntry {
	imps := f.fd.Imports()
	out := make([]*fileEntry, 0, imps.Len())
	for i := 0; i < imps.Len(); i++ {
		if dep := f.side.byPath[imps.Get(i).Path()]; dep != nil {
			out = append(out, dep)
		}
	}
	return out
}

func (f *fileEntry) visibleImports() []*fileEntry {
	seen := map[*fileEntry]bool{f: true}
	out := []*fileEntry{f}
	direct := f.directImports()
	for _, d := range direct {
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	var walkPublic func(cur *fileEntry)
	walkPublic = func(cur *fileEntry) {
		imps := cur.fd.Imports()
		for i := 0; i < imps.Len(); i++ {
			imp := imps.Get(i)
			dep := cur.side.byPath[imp.Path()]
			if dep == nil || !imp.IsPublic || seen[dep] {
				continue
			}
			seen[dep] = true
			out = append(out, dep)
			walkPublic(dep)
		}
	}
	for _, d := range direct {
		walkPublic(d)
	}
	return out
}

func (f *fileEntry) referencedFullNames() []string {
	fd := f.fd
	seen := make(map[protoreflect.FullName]bool)
	out := []string{}
	add := func(n protoreflect.FullName) {
		if n == "" || seen[n] {
			return
		}
		seen[n] = true
		out = append(out, string(n))
	}
	var visitOptionMsg func(m protoreflect.Message)
	visitOptionMsg = func(m protoreflect.Message) {
		if m == nil || !m.IsValid() {
			return
		}
		m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			if fd.IsExtension() {
				add(fd.FullName())
			}
			if fd.IsMap() {
				if mv := fd.MapValue(); mv.Kind() == protoreflect.MessageKind || mv.Kind() == protoreflect.GroupKind {
					v.Map().Range(func(_ protoreflect.MapKey, item protoreflect.Value) bool {
						visitOptionMsg(item.Message())
						return true
					})
				}
				return true
			}
			if fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind {
				if fd.IsList() {
					l := v.List()
					for i := 0; i < l.Len(); i++ {
						visitOptionMsg(l.Get(i).Message())
					}
				} else {
					visitOptionMsg(v.Message())
				}
			}
			return true
		})
	}
	visitOpts := func(d protoreflect.Descriptor) {
		if o := d.Options(); o != nil {
			visitOptionMsg(o.ProtoReflect())
		}
	}
	visitField := func(fld protoreflect.FieldDescriptor) {
		if fld.IsExtension() {
			add(fld.ContainingMessage().FullName())
		}
		typed := fld
		if fld.IsMap() {
			typed = fld.MapValue()
		}
		switch typed.Kind() {
		case protoreflect.MessageKind, protoreflect.GroupKind:
			add(typed.Message().FullName())
		case protoreflect.EnumKind:
			add(typed.Enum().FullName())
		}
		visitOpts(fld)
	}
	visitEnum := func(ed protoreflect.EnumDescriptor) {
		visitOpts(ed)
		for i := 0; i < ed.Values().Len(); i++ {
			visitOpts(ed.Values().Get(i))
		}
	}
	var visitMsg func(md protoreflect.MessageDescriptor)
	visitMsg = func(md protoreflect.MessageDescriptor) {
		if md.IsMapEntry() {
			return
		}
		visitOpts(md)
		for i := 0; i < md.ExtensionRanges().Len(); i++ {
			if ero := md.ExtensionRangeOptions(i); ero != nil {
				visitOptionMsg(ero.ProtoReflect())
			}
		}
		for i := 0; i < md.Fields().Len(); i++ {
			visitField(md.Fields().Get(i))
		}
		for i := 0; i < md.Oneofs().Len(); i++ {
			visitOpts(md.Oneofs().Get(i))
		}
		for i := 0; i < md.Enums().Len(); i++ {
			visitEnum(md.Enums().Get(i))
		}
		for i := 0; i < md.Extensions().Len(); i++ {
			visitField(md.Extensions().Get(i))
		}
		for i := 0; i < md.Messages().Len(); i++ {
			visitMsg(md.Messages().Get(i))
		}
	}

	visitOpts(fd)
	for i := 0; i < fd.Messages().Len(); i++ {
		visitMsg(fd.Messages().Get(i))
	}
	for i := 0; i < fd.Enums().Len(); i++ {
		visitEnum(fd.Enums().Get(i))
	}
	for i := 0; i < fd.Extensions().Len(); i++ {
		visitField(fd.Extensions().Get(i))
	}
	for i := 0; i < fd.Services().Len(); i++ {
		sd := fd.Services().Get(i)
		visitOpts(sd)
		for j := 0; j < sd.Methods().Len(); j++ {
			mtd := sd.Methods().Get(j)
			add(mtd.Input().FullName())
			add(mtd.Output().FullName())
			visitOpts(mtd)
		}
	}
	return out
}

func declaredFileSyntax(fe *fileEntry) string {
	switch fe.fd.Syntax() {
	case protoreflect.Proto3:
		return "proto3"
	case protoreflect.Editions:
		return "editions"
	case protoreflect.Proto2:
		if len(fe.fd.SourceLocations().ByPath(protoreflect.SourcePath{12}).Path) > 0 || fe.proto.GetSyntax() == "proto2" {
			return "proto2"
		}
		return ""
	default:
		return ""
	}
}

func (e *Env) evalFeatures(en *declEntry) ref.Val {
	edProto := descriptorEdition(en)
	ed := edition.FromProto(edProto)
	fs := &descriptorpb.FeatureSet{}
	stdMsg := fs.ProtoReflect()
	fields := stdMsg.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		f := fields.Get(i)
		val, err := resolveStandardFeature(en.desc, ed, f)
		if err != nil {
			return types.NewErr("features(%s): %v", en.desc.FullName(), err)
		}
		stdMsg.Set(f, val)
	}
	if fld, ok := en.desc.(protoreflect.FieldDescriptor); ok {
		applyFieldModifierFeatures(fld, fs)
	}
	dynFS := dynamicpb.NewMessage(stdMsg.Descriptor())
	stdMsg.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		dynFS.Set(f, v)
		return true
	})

	sideFeatures := e.featureExts
	if en.side != nil && en.side.celFeatureExts != nil {
		sideFeatures = en.side.celFeatureExts
	}
	for extName, dstXT := range sideFeatures {
		srcXT := dstXT
		if en.side != nil {
			if sideXT, ok := en.side.featureExts[extName]; ok {
				srcXT = sideXT
			}
		}
		srcFields := srcXT.TypeDescriptor().Message().Fields()
		dstMsgDesc := dstXT.TypeDescriptor().Message()
		dstFields := dstMsgDesc.Fields()
		val := dynamicpb.NewMessage(dstMsgDesc)
		for i := 0; i < srcFields.Len(); i++ {
			sf := srcFields.Get(i)
			resolved, err := resolveCustomFeature(en.desc, edProto, srcXT, sf)
			if err != nil {
				if !hasEditionDefaultFor(sf, edProto) {
					if expVal, ok := resolveExplicitCustomFeature(en.desc, srcXT.TypeDescriptor(), sf); ok {
						if df := dstFields.ByNumber(sf.Number()); df != nil {
							if adapted, aOK := adaptProtoreflectFieldValue(val, sf, df, expVal); aOK {
								val.Set(df, adapted)
							}
						}
					}
					continue
				}
				return types.NewErr("features(%s): %v", en.desc.FullName(), err)
			}
			if df := dstFields.ByNumber(sf.Number()); df != nil {
				if adapted, aOK := adaptProtoreflectFieldValue(val, sf, df, resolved); aOK {
					val.Set(df, adapted)
				}
			}
		}
		dynFS.Set(dstXT.TypeDescriptor(), protoreflect.ValueOfMessage(val))
	}
	return e.toCELVal(dynFS)
}

func resolveStandardFeature(
	elem protoreflect.Descriptor,
	ed edition.Edition,
	f protoreflect.FieldDescriptor,
) (protoreflect.Value, error) {
	if hasRF, ok := elem.(interface {
		ResolvedFeatures() *descriptorpb.FeatureSet
	}); ok {
		if rf := hasRF.ResolvedFeatures(); rf != nil {
			rfm := rf.ProtoReflect()
			if rfm.Has(f) {
				return rfm.Get(f), nil
			}
		}
	}
	if elem != nil && elem.ParentFile() != nil && elem.ParentFile().Syntax() == protoreflect.Editions {
		for cur := elem; cur != nil; cur = cur.Parent() {
			opts := cur.Options()
			if opts == nil {
				continue
			}
			om := opts.ProtoReflect()
			featField := om.Descriptor().Fields().ByName("features")
			if featField == nil || !om.Has(featField) {
				continue
			}
			fm := om.Get(featField).Message()
			if fm.Has(f) {
				return fm.Get(f), nil
			}
		}
	}
	res, err := edition.NewDefaultResolver(ed)
	if err == nil && res != nil {
		bm := res.Baseline().ProtoReflect()
		if bm.Has(f) {
			return bm.Get(f), nil
		}
	}
	return resolveEditionDefaultValue(f, ed.ToProto())
}

func resolveCustomFeature(
	elem protoreflect.Descriptor,
	ed descriptorpb.Edition,
	srcXT protoreflect.ExtensionType,
	sf protoreflect.FieldDescriptor,
) (protoreflect.Value, error) {
	extDesc := srcXT.TypeDescriptor()
	isEditions := elem != nil && elem.ParentFile() != nil && elem.ParentFile().Syntax() == protoreflect.Editions

	// Check explicit override on `elem` itself first before `[ctype = CORD]` synthesis on fields.
	if isEditions {
		if expVal, ok := extractExplicitCustomFeatureOn(elem, extDesc, sf); ok {
			return expVal, nil
		}
	}
	if fld, isField := elem.(protoreflect.FieldDescriptor); isField &&
		ed <= descriptorpb.Edition_EDITION_2023 &&
		extDesc.FullName() == "pb.cpp" &&
		sf.Name() == "string_type" &&
		sf.Kind() == protoreflect.EnumKind {
		if fopts, ok := fld.Options().(*descriptorpb.FieldOptions); ok &&
			fopts != nil && fopts.Ctype != nil && fopts.GetCtype() == descriptorpb.FieldOptions_CORD {
			if ev := sf.Enum().Values().ByName("CORD"); ev != nil {
				return protoreflect.ValueOfEnum(ev.Number()), nil
			}
		}
	}
	if isEditions && elem != nil {
		for cur := elem.Parent(); cur != nil; cur = cur.Parent() {
			if expVal, ok := extractExplicitCustomFeatureOn(cur, extDesc, sf); ok {
				return expVal, nil
			}
		}
	}
	return resolveEditionDefaultValue(sf, ed)
}

func resolveEditionDefaultValue(sf protoreflect.FieldDescriptor, ed descriptorpb.Edition) (protoreflect.Value, error) {
	fo, ok := sf.Options().(*descriptorpb.FieldOptions)
	if !ok || fo == nil {
		return protoreflect.Value{}, fmt.Errorf("feature field %s has no field options", sf.FullName())
	}
	var best *descriptorpb.FieldOptions_EditionDefault
	for _, def := range fo.GetEditionDefaults() {
		if def.GetEdition() <= ed && (best == nil || def.GetEdition() >= best.GetEdition()) {
			best = def
		}
	}
	if best == nil {
		return protoreflect.Value{}, fmt.Errorf("feature field %s has no edition_defaults entry <= %v", sf.FullName(), ed)
	}
	return parseEditionDefaultValue(sf, best.GetValue())
}

func parseEditionDefaultValue(sf protoreflect.FieldDescriptor, raw string) (protoreflect.Value, error) {
	trimmed := strings.TrimSpace(raw)
	switch sf.Kind() {
	case protoreflect.BoolKind:
		switch trimmed {
		case "true", "True", "t", "1":
			return protoreflect.ValueOfBool(true), nil
		case "false", "False", "f", "0":
			return protoreflect.ValueOfBool(false), nil
		default:
			return protoreflect.Value{}, fmt.Errorf("invalid bool default %q for %s", raw, sf.FullName())
		}
	case protoreflect.EnumKind:
		if ev := sf.Enum().Values().ByName(protoreflect.Name(trimmed)); ev != nil {
			return protoreflect.ValueOfEnum(ev.Number()), nil
		}
		if n, err := strconv.ParseInt(trimmed, 0, 32); err == nil {
			num := protoreflect.EnumNumber(n)
			if !sf.Enum().IsClosed() || sf.Enum().Values().ByNumber(num) != nil {
				return protoreflect.ValueOfEnum(num), nil
			}
		}
		return protoreflect.Value{}, fmt.Errorf("invalid enum default %q for %s", raw, sf.FullName())
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		n, err := strconv.ParseInt(trimmed, 0, 32)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfInt32(int32(n)), nil
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		n, err := strconv.ParseInt(trimmed, 0, 64)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfInt64(n), nil
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		n, err := strconv.ParseUint(trimmed, 0, 32)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfUint32(uint32(n)), nil
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		n, err := strconv.ParseUint(trimmed, 0, 64)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfUint64(n), nil
	case protoreflect.FloatKind:
		switch strings.ToLower(trimmed) {
		case "inf", "+inf", "infinity", "+infinity":
			return protoreflect.ValueOfFloat32(float32(math.Inf(1))), nil
		case "-inf", "-infinity":
			return protoreflect.ValueOfFloat32(float32(math.Inf(-1))), nil
		case "nan":
			return protoreflect.ValueOfFloat32(float32(math.NaN())), nil
		}
		n, err := strconv.ParseFloat(trimmed, 32)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfFloat32(float32(n)), nil
	case protoreflect.DoubleKind:
		switch strings.ToLower(trimmed) {
		case "inf", "+inf", "infinity", "+infinity":
			return protoreflect.ValueOfFloat64(math.Inf(1)), nil
		case "-inf", "-infinity":
			return protoreflect.ValueOfFloat64(math.Inf(-1)), nil
		case "nan":
			return protoreflect.ValueOfFloat64(math.NaN()), nil
		}
		n, err := strconv.ParseFloat(trimmed, 64)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfFloat64(n), nil
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(raw), nil
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes([]byte(raw)), nil
	case protoreflect.MessageKind, protoreflect.GroupKind:
		msg := dynamicpb.NewMessage(sf.Message())
		if err := (prototext.UnmarshalOptions{Resolver: new(protoregistry.Types)}).Unmarshal([]byte(raw), msg); err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfMessage(msg), nil
	default:
		return protoreflect.Value{}, fmt.Errorf("unsupported feature kind %v on %s", sf.Kind(), sf.FullName())
	}
}

func descriptorEdition(en *declEntry) descriptorpb.Edition {
	if en != nil && en.file != nil {
		switch en.file.fd.Syntax() {
		case protoreflect.Proto2:
			return descriptorpb.Edition_EDITION_PROTO2
		case protoreflect.Proto3:
			return descriptorpb.Edition_EDITION_PROTO3
		case protoreflect.Editions:
			return en.file.proto.GetEdition()
		}
	}
	return descriptorpb.Edition_EDITION_UNKNOWN
}

func hasEditionDefaultFor(sf protoreflect.FieldDescriptor, edition descriptorpb.Edition) bool {
	fo, ok := sf.Options().(*descriptorpb.FieldOptions)
	if !ok || fo == nil {
		return false
	}
	for _, def := range fo.GetEditionDefaults() {
		if def.GetEdition() <= edition {
			return true
		}
	}
	return false
}

func resolveExplicitCustomFeature(elem protoreflect.Descriptor, extDesc protoreflect.FieldDescriptor, sf protoreflect.FieldDescriptor) (protoreflect.Value, bool) {
	if elem == nil || elem.ParentFile() == nil || elem.ParentFile().Syntax() != protoreflect.Editions {
		return protoreflect.Value{}, false
	}
	for cur := elem; cur != nil; cur = cur.Parent() {
		if v, ok := extractExplicitCustomFeatureOn(cur, extDesc, sf); ok {
			return v, true
		}
	}
	return protoreflect.Value{}, false
}

func extractExplicitCustomFeatureOn(cur protoreflect.Descriptor, extDesc protoreflect.FieldDescriptor, sf protoreflect.FieldDescriptor) (protoreflect.Value, bool) {
	if cur == nil {
		return protoreflect.Value{}, false
	}
	opts := cur.Options()
	if opts == nil {
		return protoreflect.Value{}, false
	}
	om := opts.ProtoReflect()
	featField := om.Descriptor().Fields().ByName("features")
	if featField == nil || !om.Has(featField) {
		return protoreflect.Value{}, false
	}
	fm := om.Get(featField).Message()
	if fm.Has(extDesc) {
		extMsg := fm.Get(extDesc).Message()
		if tf := extMsg.Descriptor().Fields().ByNumber(sf.Number()); tf != nil && extMsg.Has(tf) {
			return extMsg.Get(tf), true
		}
		return protoreflect.Value{}, false
	}
	var matchedMsg protoreflect.Message
	fm.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.IsExtension() && fd.Number() == extDesc.Number() && fd.Kind() == protoreflect.MessageKind && !fd.IsList() {
			matchedMsg = v.Message()
			return false
		}
		return true
	})
	if matchedMsg != nil {
		if tf := matchedMsg.Descriptor().Fields().ByNumber(sf.Number()); tf != nil && matchedMsg.Has(tf) {
			return matchedMsg.Get(tf), true
		}
		return protoreflect.Value{}, false
	}
	raw := fm.GetUnknown()
	var mergedSub []byte
	for len(raw) > 0 {
		num, wtyp, tagLen := protowire.ConsumeTag(raw)
		if tagLen < 0 {
			break
		}
		raw = raw[tagLen:]
		if num == extDesc.Number() && wtyp == protowire.BytesType {
			sub, n := protowire.ConsumeBytes(raw)
			if n < 0 {
				break
			}
			mergedSub = append(mergedSub, sub...)
			raw = raw[n:]
			continue
		}
		valLen := protowire.ConsumeFieldValue(num, wtyp, raw)
		if valLen < 0 {
			break
		}
		raw = raw[valLen:]
	}
	if len(mergedSub) > 0 {
		dynExt := dynamicpb.NewMessage(extDesc.Message())
		if err := (proto.UnmarshalOptions{AllowPartial: true, Resolver: new(protoregistry.Types)}).Unmarshal(mergedSub, dynExt); err == nil {
			if tf := dynExt.Descriptor().Fields().ByNumber(sf.Number()); tf != nil && dynExt.Has(tf) {
				return dynExt.Get(tf), true
			}
		}
	}
	return protoreflect.Value{}, false
}

func adaptProtoreflectFieldValue(
	dstContainer protoreflect.Message,
	sf, df protoreflect.FieldDescriptor,
	v protoreflect.Value,
) (protoreflect.Value, bool) {
	if sf.IsList() != df.IsList() || sf.IsMap() != df.IsMap() || sf.Kind() != df.Kind() || df.IsMap() {
		return protoreflect.Value{}, false
	}
	if df.IsList() {
		srcList := v.List()
		dstList := dstContainer.NewField(df).List()
		for i := 0; i < srcList.Len(); i++ {
			elem, ok := adaptProtoreflectSingleElem(df, srcList.Get(i))
			if !ok {
				return protoreflect.Value{}, false
			}
			dstList.Append(elem)
		}
		return protoreflect.ValueOfList(dstList), true
	}
	return adaptProtoreflectSingleElem(df, v)
}

func adaptProtoreflectSingleElem(df protoreflect.FieldDescriptor, v protoreflect.Value) (protoreflect.Value, bool) {
	switch df.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		srcMsg := v.Message()
		if srcMsg.Descriptor() == df.Message() {
			return v, true
		}
		raw, err := (proto.MarshalOptions{AllowPartial: true}).Marshal(srcMsg.Interface())
		if err != nil {
			return protoreflect.Value{}, false
		}
		dstMsg := dynamicpb.NewMessage(df.Message())
		if err := (proto.UnmarshalOptions{AllowPartial: true, Resolver: new(protoregistry.Types)}).Unmarshal(raw, dstMsg); err != nil {
			return protoreflect.Value{}, false
		}
		return protoreflect.ValueOfMessage(dstMsg), true
	case protoreflect.EnumKind:
		return protoreflect.ValueOfEnum(v.Enum()), true
	default:
		return v, true
	}
}

func applyFieldModifierFeatures(fld protoreflect.FieldDescriptor, fs *descriptorpb.FeatureSet) {
	switch {
	case fld.Cardinality() == protoreflect.Required:
		fs.FieldPresence = descriptorpb.FeatureSet_LEGACY_REQUIRED.Enum()
	case fld.Syntax() == protoreflect.Proto3 && (fld.HasOptionalKeyword() || (fld.ContainingOneof() != nil && !fld.ContainingOneof().IsSynthetic())):
		fs.FieldPresence = descriptorpb.FeatureSet_EXPLICIT.Enum()
	}
	if fld.Kind() == protoreflect.GroupKind {
		fs.MessageEncoding = descriptorpb.FeatureSet_DELIMITED.Enum()
	}
	if fld.IsList() && !fld.IsMap() {
		switch fld.Kind() {
		case protoreflect.MessageKind, protoreflect.GroupKind, protoreflect.StringKind, protoreflect.BytesKind:
		default:
			if fld.IsPacked() {
				fs.RepeatedFieldEncoding = descriptorpb.FeatureSet_PACKED.Enum()
			} else {
				fs.RepeatedFieldEncoding = descriptorpb.FeatureSet_EXPANDED.Enum()
			}
		}
	}
}

func (e *Env) evalOptions(en *declEntry) ref.Val {
	o := en.desc.Options()
	if o == nil {
		return e.adapter.NativeToValue(map[string]any{})
	}
	return e.adapter.NativeToValue(extractOptionsMap(o.ProtoReflect()))
}

func extractOptionsMap(m protoreflect.Message) map[string]any {
	out := make(map[string]any)
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		name := string(fd.Name())
		if fd.IsExtension() {
			name = "(" + string(fd.FullName()) + ")"
		}
		out[name] = extractOptionFieldValue(fd, v)
		return true
	})
	return out
}

func extractOptionFieldValue(fd protoreflect.FieldDescriptor, v protoreflect.Value) any {
	if fd.IsList() {
		l := v.List()
		out := make([]any, l.Len())
		for i := 0; i < l.Len(); i++ {
			out[i] = extractOptionElemValue(fd, l.Get(i))
		}
		return out
	}
	if fd.IsMap() {
		mp := v.Map()
		out := make(map[string]any, mp.Len())
		mp.Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
			out[fmt.Sprint(k.Interface())] = extractOptionElemValue(fd.MapValue(), mv)
			return true
		})
		return out
	}
	return extractOptionElemValue(fd, v)
}

func extractOptionElemValue(fd protoreflect.FieldDescriptor, v protoreflect.Value) any {
	switch fd.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return extractOptionsMap(v.Message())
	case protoreflect.EnumKind:
		if ev := fd.Enum().Values().ByNumber(v.Enum()); ev != nil {
			return string(ev.Name())
		}
		return int64(v.Enum())
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return int64(int32(v.Int()))
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return uint64(uint32(v.Uint()))
	case protoreflect.FloatKind:
		return float64(float32(v.Float()))
	default:
		return v.Interface()
	}
}

func (e *Env) evalUnique(v ref.Val) ref.Val {
	l, ok := v.(traits.Lister)
	if !ok {
		return types.NewErr("unique: %s is not a list", v.Type().TypeName())
	}
	seen := make(map[string]bool)
	var out []ref.Val
	uk := uniqueKeyer{}
	for it := l.Iterator(); it.HasNext() == types.True; {
		item := it.Next()
		k, err := uk.key(item)
		if err != nil {
			return types.NewErr("unique: %v", err)
		}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, item)
	}
	return e.adapter.NativeToValue(out)
}

type uniqueKeyer struct{ nans int }

func (uk *uniqueKeyer) key(m ref.Val) (string, error) {
	if m.Type() == types.NullType {
		return "null", nil
	}
	if m.Type() == types.TypeType {
		return "t" + m.(ref.Type).TypeName(), nil
	}
	switch x := m.Value().(type) {
	case bool:
		return fmt.Sprintf("b%t", x), nil
	case int64:
		return "n" + strconv.FormatInt(x, 10), nil
	case uint64:
		return "n" + strconv.FormatUint(x, 10), nil
	case float64:
		switch {
		case math.IsNaN(x):
			uk.nans++
			return "nan" + strconv.Itoa(uk.nans), nil
		case x == math.Trunc(x) && x >= math.MinInt64 && x < math.MaxInt64:
			return "n" + strconv.FormatInt(int64(x), 10), nil
		case x == math.Trunc(x) && x >= 0 && x < math.MaxUint64:
			return "n" + strconv.FormatUint(uint64(x), 10), nil
		}
		return "f" + strconv.FormatFloat(x, 'g', -1, 64), nil
	case string:
		return "s" + x, nil
	case []byte:
		return "y" + string(x), nil
	case time.Duration:
		return "d" + strconv.FormatInt(int64(x), 10), nil
	case time.Time:
		return "T" + strconv.FormatInt(x.Unix(), 10) + "." + strconv.Itoa(x.Nanosecond()), nil
	case proto.Message:
		b, err := (proto.MarshalOptions{Deterministic: true}).Marshal(x)
		if err != nil {
			return "", err
		}
		return "m" + m.Type().TypeName() + "\x00" + string(b), nil
	}
	sized := func(s string) string { return strconv.Itoa(len(s)) + ":" + s }
	switch c := m.(type) {
	case traits.Mapper:
		var entries []string
		for it := c.Iterator(); it.HasNext() == types.True; {
			mk := it.Next()
			kk, err := uk.key(mk)
			if err != nil {
				return "", err
			}
			vk, err := uk.key(c.Get(mk))
			if err != nil {
				return "", err
			}
			entries = append(entries, sized(kk)+sized(vk))
		}
		sort.Strings(entries)
		return "{" + strings.Join(entries, "") + "}", nil
	case traits.Lister:
		var items []string
		for it := c.Iterator(); it.HasNext() == types.True; {
			ik, err := uk.key(it.Next())
			if err != nil {
				return "", err
			}
			items = append(items, sized(ik))
		}
		return "[" + strings.Join(items, "") + "]", nil
	}
	return "", fmt.Errorf("type %s is not comparable in unique()", m.Type().TypeName())
}

func findPackageCycles(files []*fileEntry) [][]string {
	edgeSet := make(map[string]map[string]bool)
	nodesMap := make(map[string]bool)
	for _, f := range files {
		p := string(f.fd.Package())
		if p == "" {
			continue
		}
		nodesMap[p] = true
		imps := f.fd.Imports()
		for i := 0; i < imps.Len(); i++ {
			q := string(imps.Get(i).Package())
			if q == "" || q == p {
				continue // packageless or intra-package import is not a package cycle
			}
			nodesMap[q] = true
			if edgeSet[p] == nil {
				edgeSet[p] = make(map[string]bool)
			}
			edgeSet[p][q] = true
		}
	}

	nodes := make([]string, 0, len(nodesMap))
	for p := range nodesMap {
		nodes = append(nodes, p)
	}
	sort.Strings(nodes)

	adj := make(map[string][]string, len(edgeSet))
	for p, m := range edgeSet {
		qs := make([]string, 0, len(m))
		for q := range m {
			qs = append(qs, q)
		}
		sort.Strings(qs)
		adj[p] = qs
	}

	index := make(map[string]int, len(nodes))
	low := make(map[string]int, len(nodes))
	onStack := make(map[string]bool, len(nodes))
	var stack []string
	nextIdx := 1
	var cycles [][]string

	var strongConnect func(v string)
	strongConnect = func(v string) {
		index[v] = nextIdx
		low[v] = nextIdx
		nextIdx++
		stack = append(stack, v)
		onStack[v] = true

		for _, w := range adj[v] {
			if index[w] == 0 {
				strongConnect(w)
				if low[w] < low[v] {
					low[v] = low[w]
				}
			} else if onStack[w] && index[w] < low[v] {
				low[v] = index[w]
			}
		}

		if low[v] == index[v] {
			var comp []string
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp = append(comp, w)
				if w == v {
					break
				}
			}
			if len(comp) >= 2 {
				sort.Strings(comp)
				cycles = append(cycles, comp)
			}
		}
	}

	for _, n := range nodes {
		if index[n] == 0 {
			strongConnect(n)
		}
	}
	slices.SortFunc(cycles, func(a, b []string) int {
		return strings.Compare(a[0], b[0])
	})
	return cycles
}

const googleProtobufAnyFullName = protoreflect.FullName("google.protobuf.Any")

type combinedAnyResolver struct {
	newFamily *isolatedFamilyResolver
	oldFamily *isolatedFamilyResolver
}

func (r *combinedAnyResolver) FindMessageByName(message protoreflect.FullName) (protoreflect.MessageType, error) {
	if r.newFamily != nil {
		if mt, err := r.newFamily.FindMessageByName(message); err == nil {
			return mt, nil
		}
	}
	if r.oldFamily != nil {
		if mt, err := r.oldFamily.FindMessageByName(message); err == nil {
			return mt, nil
		}
	}
	return nil, protoregistry.NotFound
}

func (r *combinedAnyResolver) FindMessageByURL(url string) (protoreflect.MessageType, error) {
	if r.newFamily != nil {
		if mt, err := r.newFamily.FindMessageByURL(url); err == nil {
			return mt, nil
		}
	}
	if r.oldFamily != nil {
		if mt, err := r.oldFamily.FindMessageByURL(url); err == nil {
			return mt, nil
		}
	}
	return nil, protoregistry.NotFound
}

func (r *combinedAnyResolver) FindExtensionByName(field protoreflect.FullName) (protoreflect.ExtensionType, error) {
	if r.newFamily != nil {
		if xt, err := r.newFamily.FindExtensionByName(field); err == nil {
			return xt, nil
		}
	}
	if r.oldFamily != nil {
		if xt, err := r.oldFamily.FindExtensionByName(field); err == nil {
			return xt, nil
		}
	}
	return nil, protoregistry.NotFound
}

func (r *combinedAnyResolver) FindExtensionByNumber(message protoreflect.FullName, field protoreflect.FieldNumber) (protoreflect.ExtensionType, error) {
	if r.newFamily != nil {
		if xt, err := r.newFamily.FindExtensionByNumber(message, field); err == nil {
			return xt, nil
		}
	}
	if r.oldFamily != nil {
		if xt, err := r.oldFamily.FindExtensionByNumber(message, field); err == nil {
			return xt, nil
		}
	}
	return nil, protoregistry.NotFound
}

// isolatedCELRegistry wraps `cel-go`'s `types.Registry` + `pb.Db` so `google.protobuf.Any`
// unpacking and equality never consult `protoregistry.GlobalTypes` (`REQ-schema-registry-isolation`).
type isolatedCELRegistry struct {
	reg         *types.Registry
	pbdb        *pb.Db
	anyResolver *combinedAnyResolver
}

func newIsolatedCELRegistry(
	celFiles []protoreflect.FileDescriptor,
	newFamily, oldFamily *isolatedFamilyResolver,
) (*isolatedCELRegistry, error) {
	reg, err := types.NewProtoRegistry()
	if err != nil {
		return nil, err
	}
	pbdb := pb.NewDb()
	r := &isolatedCELRegistry{
		reg:         reg,
		pbdb:        pbdb,
		anyResolver: &combinedAnyResolver{newFamily: newFamily, oldFamily: oldFamily},
	}
	for _, fd := range pb.CollectFileDescriptorSet(&descriptorpb.FileDescriptorProto{}) {
		if err := r.RegisterDescriptor(fd); err != nil {
			return nil, err
		}
	}
	for _, fd := range celFiles {
		if err := r.RegisterDescriptor(fd); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *isolatedCELRegistry) RegisterDescriptor(fd protoreflect.FileDescriptor) error {
	if _, err := r.pbdb.RegisterDescriptor(fd); err != nil {
		return err
	}
	return r.reg.RegisterDescriptor(fd)
}

func (r *isolatedCELRegistry) RegisterType(ts ...ref.Type) error {
	return r.reg.RegisterType(ts...)
}

func (r *isolatedCELRegistry) EnumValue(enumName string) ref.Val {
	return r.reg.EnumValue(enumName)
}

func (r *isolatedCELRegistry) FindIdent(identName string) (ref.Val, bool) {
	return r.reg.FindIdent(identName)
}

func (r *isolatedCELRegistry) FindStructType(structType string) (*types.Type, bool) {
	return r.reg.FindStructType(structType)
}

func (r *isolatedCELRegistry) FindStructFieldNames(structType string) ([]string, bool) {
	return r.reg.FindStructFieldNames(structType)
}

func isSingularAnyField(fd *pb.FieldDescription) bool {
	if fd == nil || fd.IsList() || fd.IsMap() {
		return false
	}
	d := fd.Descriptor()
	return d.Kind() == protoreflect.MessageKind && d.Message().FullName() == googleProtobufAnyFullName
}

func (r *isolatedCELRegistry) FindStructFieldType(structType, fieldName string) (*types.FieldType, bool) {
	ft, found := r.reg.FindStructFieldType(structType, fieldName)
	if !found || ft == nil {
		return ft, found
	}
	cleanType := strings.TrimPrefix(structType, ".")
	if td, ok := r.pbdb.DescribeType(cleanType); ok {
		if fd, ok := td.FieldByName(fieldName); ok && isSingularAnyField(fd) {
			cp := *ft
			cp.GetFrom = r.isolatedAnyGetFrom(fd)
			return &cp, true
		}
	}
	return ft, true
}

func (r *isolatedCELRegistry) NewValue(structType string, fields map[string]ref.Val) ref.Val {
	v := r.reg.NewValue(structType, fields)
	if types.IsUnknownOrError(v) {
		return v
	}
	if pm, ok := v.Value().(proto.Message); ok {
		return r.NativeToValue(pm)
	}
	return v
}

func (r *isolatedCELRegistry) isolatedAnyGetFrom(fd *pb.FieldDescription) ref.FieldGetter {
	return func(target any) (any, error) {
		v, ok := target.(proto.Message)
		if !ok {
			return nil, fmt.Errorf("unsupported field selection target: (%T)%v", target, target)
		}
		pbRef := v.ProtoReflect()
		pbDesc := pbRef.Descriptor()
		var rawMsg protoreflect.Message
		if pbDesc == fd.Descriptor().ContainingMessage() {
			rawMsg = pbRef.Get(fd.Descriptor()).Message()
		} else {
			rawMsg = pbRef.Get(pbDesc.Fields().ByName(protoreflect.Name(fd.Name()))).Message()
		}
		return r.unpackIsolatedAny(rawMsg)
	}
}

func extractAnyWireFields(refMsg protoreflect.Message) (string, []byte) {
	if refMsg == nil || !refMsg.IsValid() {
		return "", nil
	}
	desc := refMsg.Descriptor()
	var typeURL string
	var val []byte
	if f1 := desc.Fields().ByNumber(1); f1 != nil {
		typeURL = refMsg.Get(f1).String()
	}
	if f2 := desc.Fields().ByNumber(2); f2 != nil {
		val = refMsg.Get(f2).Bytes()
	}
	return typeURL, val
}

func (r *isolatedCELRegistry) unpackIsolatedAny(refMsg protoreflect.Message) (any, error) {
	typeURL, valBytes := extractAnyWireFields(refMsg)
	rawAny := &anypb.Any{TypeUrl: typeURL, Value: valBytes}
	dynMsg, err := anypb.UnmarshalNew(rawAny, proto.UnmarshalOptions{
		AllowPartial: true,
		Resolver:     r.anyResolver,
	})
	if err != nil {
		return nil, fmt.Errorf("unmarshal dynamic any failed: %w", err)
	}
	dynRef := dynMsg.ProtoReflect()
	if dynRef.Descriptor().FullName() == googleProtobufAnyFullName {
		return r.unpackIsolatedAny(dynRef)
	}
	if td, ok := r.pbdb.DescribeType(string(dynRef.Descriptor().FullName())); ok {
		unwrapped, isUnwrapped, uErr := td.MaybeUnwrap(dynMsg)
		if uErr != nil {
			return nil, uErr
		}
		if isUnwrapped {
			return unwrapped, nil
		}
	}
	return dynMsg, nil
}

func (r *isolatedCELRegistry) NativeToValue(value any) ref.Val {
	switch v := value.(type) {
	case nil:
		return types.NullValue
	case ref.Val:
		return v
	case *anypb.Any:
		if v == nil {
			return types.UnsupportedRefValConversionErr(v)
		}
		unpacked, err := r.unpackIsolatedAny(v.ProtoReflect())
		if err != nil {
			return types.NewErr("anypb.UnmarshalNew() failed for type %q: %v", v.GetTypeUrl(), err)
		}
		return r.NativeToValue(unpacked)
	case *structpb.NullValue, structpb.NullValue:
		return types.NullValue
	case *structpb.ListValue:
		return types.NewJSONList(r, v)
	case *structpb.Struct:
		return types.NewJSONStruct(r, v)
	case *pb.Map:
		return types.NewProtoMap(r, v)
	case protoreflect.List:
		return types.NewProtoList(r, v)
	case []string:
		return types.NewStringList(r, v)
	case []ref.Val:
		return types.NewRefValList(r, v)
	case map[string]string:
		return types.NewStringStringMap(r, v)
	case map[string]any:
		return types.NewStringInterfaceMap(r, v)
	case map[ref.Val]ref.Val:
		return types.NewRefValMap(r, v)
	case proto.Message:
		if v == nil {
			return types.UnsupportedRefValConversionErr(v)
		}
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Ptr && rv.IsNil() {
			return r.reg.NativeToValue(value)
		}
		pbRef := v.ProtoReflect()
		typeName := string(pbRef.Descriptor().FullName())
		if pbRef.Descriptor().FullName() == googleProtobufAnyFullName {
			unpacked, err := r.unpackIsolatedAny(pbRef)
			if err != nil {
				return types.NewErr("%v", err)
			}
			return r.NativeToValue(unpacked)
		}
		td, found := r.pbdb.DescribeType(typeName)
		if !found {
			return types.NewErr("unknown type: '%s'", typeName)
		}
		unwrapped, isUnwrapped, err := td.MaybeUnwrap(v)
		if err != nil {
			return types.UnsupportedRefValConversionErr(v)
		}
		if isUnwrapped {
			return r.NativeToValue(unwrapped)
		}
		typeVal, found := r.reg.FindIdent(typeName)
		if !found {
			return types.NewErr("unknown type: '%s'", typeName)
		}
		return &isolatedProtoObj{
			Val: types.NewObject(r, td, typeVal, v),
			reg: r,
			td:  td,
			msg: v,
		}
	case protoreflect.Message:
		return r.NativeToValue(v.Interface())
	case protoreflect.Value:
		return r.NativeToValue(v.Interface())
	}

	rv := reflect.ValueOf(value)
	if rv.IsValid() {
		if rv.Kind() == reflect.Ptr && !rv.IsNil() {
			rv = rv.Elem()
		}
		switch rv.Kind() {
		case reflect.Array, reflect.Slice:
			if rv.Type().Elem() != reflect.TypeOf(byte(0)) {
				return types.NewDynamicList(r, value)
			}
		case reflect.Map:
			return types.NewDynamicMap(r, value)
		}
	}
	return r.reg.NativeToValue(value)
}

type isolatedProtoObj struct {
	ref.Val
	reg *isolatedCELRegistry
	td  *pb.TypeDescription
	msg proto.Message
}

func (o *isolatedProtoObj) IsSet(field ref.Val) ref.Val {
	return o.Val.(traits.FieldTester).IsSet(field)
}

func (o *isolatedProtoObj) IsZeroValue() bool {
	return o.Val.(traits.Zeroer).IsZeroValue()
}

func (o *isolatedProtoObj) AggregateSize(sizer types.AggregateSizer) uint32 {
	if as, ok := o.Val.(types.AggregateSizeVisitor); ok {
		return as.AggregateSize(sizer)
	}
	return 1
}

func (o *isolatedProtoObj) Get(index ref.Val) ref.Val {
	if s, ok := index.(types.String); ok {
		if fd, found := o.td.FieldByName(string(s)); found && isSingularAnyField(fd) {
			fv, err := o.reg.isolatedAnyGetFrom(fd)(o.msg)
			if err != nil {
				return types.NewErrFromString(err.Error())
			}
			return o.reg.NativeToValue(fv)
		}
	}
	return o.Val.(traits.Indexer).Get(index)
}

func (o *isolatedProtoObj) Equal(other ref.Val) ref.Val {
	otherPB, ok := other.Value().(proto.Message)
	if !ok {
		return types.False
	}
	return types.Bool(equalIsolatedProtoMessages(o.msg.ProtoReflect(), otherPB.ProtoReflect(), o.reg.anyResolver))
}

func equalIsolatedProtoMessages(mx, my protoreflect.Message, resolver *combinedAnyResolver) bool {
	if mx.IsValid() != my.IsValid() || mx.Descriptor().FullName() != my.Descriptor().FullName() {
		return false
	}
	if !mx.IsValid() {
		return true
	}
	if mx.Descriptor().FullName() == googleProtobufAnyFullName {
		tx, vx := extractAnyWireFields(mx)
		ty, vy := extractAnyWireFields(my)
		if tx != ty {
			return false
		}
		if bytes.Equal(vx, vy) {
			return true
		}
		opts := proto.UnmarshalOptions{AllowPartial: true, Resolver: resolver}
		ux, err := anypb.UnmarshalNew(&anypb.Any{TypeUrl: tx, Value: vx}, opts)
		if err != nil {
			return false
		}
		uy, err := anypb.UnmarshalNew(&anypb.Any{TypeUrl: ty, Value: vy}, opts)
		if err != nil {
			return false
		}
		return equalIsolatedProtoMessages(ux.ProtoReflect(), uy.ProtoReflect(), resolver)
	}

	type extPair struct {
		fd protoreflect.FieldDescriptor
		v  protoreflect.Value
	}
	var myExts map[protoreflect.FieldNumber]extPair
	ny := 0
	my.Range(func(yfd protoreflect.FieldDescriptor, vy protoreflect.Value) bool {
		ny++
		if yfd.IsExtension() {
			if myExts == nil {
				myExts = make(map[protoreflect.FieldNumber]extPair)
			}
			myExts[yfd.Number()] = extPair{fd: yfd, v: vy}
		}
		return true
	})

	sameDesc := mx.Descriptor() == my.Descriptor()
	myFields := my.Descriptor().Fields()
	nx := 0
	eq := true
	mx.Range(func(fd protoreflect.FieldDescriptor, vx protoreflect.Value) bool {
		nx++
		if fd.IsExtension() {
			ep, ok := myExts[fd.Number()]
			if !ok || ep.fd.FullName() != fd.FullName() || ep.fd.IsList() != fd.IsList() || ep.fd.Kind() != fd.Kind() {
				eq = false
				return false
			}
			eq = equalIsolatedProtoField(fd, vx, ep.v, resolver)
			return eq
		}
		yfd := fd
		if !sameDesc {
			yfd = myFields.ByNumber(fd.Number())
			if yfd == nil || fd.IsList() != yfd.IsList() || fd.IsMap() != yfd.IsMap() || fd.Kind() != yfd.Kind() {
				eq = false
				return false
			}
			if fd.IsMap() && (fd.MapKey().Kind() != yfd.MapKey().Kind() || fd.MapValue().Kind() != yfd.MapValue().Kind()) {
				eq = false
				return false
			}
		}
		if !my.Has(yfd) {
			eq = false
			return false
		}
		eq = equalIsolatedProtoField(fd, vx, my.Get(yfd), resolver)
		return eq
	})
	return eq && nx == ny && bytes.Equal(mx.GetUnknown(), my.GetUnknown())
}

func equalIsolatedProtoField(fd protoreflect.FieldDescriptor, vx, vy protoreflect.Value, resolver *combinedAnyResolver) bool {
	if fd.IsMap() {
		mx, my := vx.Map(), vy.Map()
		if mx.Len() != my.Len() {
			return false
		}
		eq := true
		mv := fd.MapValue()
		mx.Range(func(k protoreflect.MapKey, itemX protoreflect.Value) bool {
			itemY := my.Get(k)
			if !itemY.IsValid() {
				eq = false
				return false
			}
			eq = equalIsolatedSingular(mv, itemX, itemY, resolver)
			return eq
		})
		return eq
	}
	if fd.IsList() {
		lx, ly := vx.List(), vy.List()
		if lx.Len() != ly.Len() {
			return false
		}
		for i := 0; i < lx.Len(); i++ {
			if !equalIsolatedSingular(fd, lx.Get(i), ly.Get(i), resolver) {
				return false
			}
		}
		return true
	}
	return equalIsolatedSingular(fd, vx, vy, resolver)
}

func equalIsolatedSingular(fd protoreflect.FieldDescriptor, vx, vy protoreflect.Value, resolver *combinedAnyResolver) bool {
	switch fd.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return equalIsolatedProtoMessages(vx.Message(), vy.Message(), resolver)
	case protoreflect.BytesKind:
		return bytes.Equal(vx.Bytes(), vy.Bytes())
	default:
		return vx.Interface() == vy.Interface()
	}
}
