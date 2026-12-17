// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gcimporter

import (
	"bytes"
	"encoding/binary"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/go-x-tools/internal/pkgbits"
)

func putUvarint(buf *bytes.Buffer, x uint64) {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], x)
	buf.Write(tmp[:n])
}

func putVarint(buf *bytes.Buffer, x int64) {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutVarint(tmp[:], x)
	buf.Write(tmp[:n])
}

type iexportStringTable struct {
	buf  bytes.Buffer
	offs map[string]uint64
}

func (st *iexportStringTable) off(s string) uint64 {
	if st.offs == nil {
		st.offs = make(map[string]uint64)
	}
	if off, ok := st.offs[s]; ok {
		return off
	}
	off := uint64(st.buf.Len())
	putUvarint(&st.buf, uint64(len(s)))
	st.buf.WriteString(s)
	st.offs[s] = off
	return off
}

type rawIExportManifestPkg struct {
	path  string
	name  string
	decls map[string][]byte
}

func buildRawIExportStream(pkgs []rawIExportManifestPkg, extraDecl func(*iexportStringTable, *bytes.Buffer) map[string]uint64) []byte {
	var st iexportStringTable
	var declData bytes.Buffer

	pkgSymOffs := make([]map[string]uint64, len(pkgs))
	for i, pkg := range pkgs {
		pkgSymOffs[i] = make(map[string]uint64, len(pkg.decls))
		for sym, raw := range pkg.decls {
			off := uint64(declData.Len())
			declData.Write(raw)
			pkgSymOffs[i][sym] = off
		}
	}
	if extraDecl != nil {
		for sym, off := range extraDecl(&st, &declData) {
			pkgSymOffs[0][sym] = off
		}
	}

	var indexBuf bytes.Buffer
	putUvarint(&indexBuf, uint64(len(pkgs)))
	for i, pkg := range pkgs {
		pathOff := st.off(pkg.path)
		nameOff := st.off(pkg.name)
		putUvarint(&indexBuf, pathOff)
		putUvarint(&indexBuf, nameOff)
		putUvarint(&indexBuf, 0) // height
		putUvarint(&indexBuf, uint64(len(pkgSymOffs[i])))
		for sym, off := range pkgSymOffs[i] {
			putUvarint(&indexBuf, st.off(sym))
			putUvarint(&indexBuf, off)
		}
	}

	var out bytes.Buffer
	putUvarint(&out, iexportVersionCurrent)
	putUvarint(&out, uint64(st.buf.Len()))
	putUvarint(&out, uint64(declData.Len()))
	out.Write(st.buf.Bytes())
	out.Write(declData.Bytes())
	out.Write(indexBuf.Bytes())
	return out.Bytes()
}

func requireCausalErr(t *testing.T, err error, wantSubstr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", wantSubstr)
	}
	if !strings.Contains(err.Error(), wantSubstr) {
		t.Fatalf("error = %q, want substring %q", err.Error(), wantSubstr)
	}
}

func TestIImportRejectsPredeclaredMutations(t *testing.T) {
	origUnsafeNames := slices.Clone(types.Unsafe.Scope().Names())
	origUnsafeImports := len(types.Unsafe.Imports())
	anyIface := types.Unalias(types.Universe.Lookup("any").Type()).(*types.Interface)
	if anyIface.IsImplicit() {
		t.Fatalf("precondition failed: predeclared any is already implicit")
	}

	checkInvariants := func(t *testing.T) {
		t.Helper()
		if got := types.Unsafe.Scope().Names(); !slices.Equal(got, origUnsafeNames) {
			t.Fatalf("types.Unsafe.Scope().Names() mutated: got %v, want %v", got, origUnsafeNames)
		}
		if got := len(types.Unsafe.Imports()); got != origUnsafeImports {
			t.Fatalf("types.Unsafe.Imports() mutated: got %d, want %d", got, origUnsafeImports)
		}
		if anyIface.IsImplicit() {
			t.Fatalf("types.Universe predeclared any was mutated to implicit")
		}
	}

	t.Run("RootUnsafeRejected", func(t *testing.T) {
		var varDecl bytes.Buffer
		varDecl.WriteByte(varTag)
		putVarint(&varDecl, 0)  // NoPos
		putUvarint(&varDecl, 1) // int

		data := buildRawIExportStream([]rawIExportManifestPkg{
			{path: "", name: "unsafe", decls: map[string][]byte{"Injected": varDecl.Bytes()}},
			{path: "example.com/dep", name: "dep"},
		}, nil)
		imports := map[string]*types.Package{
			"unsafe":          types.Unsafe,
			"example.com/dep": types.NewPackage("example.com/dep", "dep"),
		}
		_, err := IImportData(token.NewFileSet(), imports, data, "unsafe")
		requireCausalErr(t, err, `cannot import predeclared package "unsafe"`)
		checkInvariants(t)
	})

	t.Run("UnsafeManifestWithDeclsRejected", func(t *testing.T) {
		var varDecl bytes.Buffer
		varDecl.WriteByte(varTag)
		putVarint(&varDecl, 0)
		putUvarint(&varDecl, 1)

		data := buildRawIExportStream([]rawIExportManifestPkg{
			{path: "example.com/p", name: "p"},
			{path: "unsafe", name: "unsafe", decls: map[string][]byte{"Injected": varDecl.Bytes()}},
		}, nil)
		imports := map[string]*types.Package{"unsafe": types.Unsafe}
		_, err := IImportData(token.NewFileSet(), imports, data, "example.com/p")
		requireCausalErr(t, err, `unexpected declarations in predeclared package "unsafe"`)
		checkInvariants(t)
	})

	t.Run("GetPackagesReturningTypesUnsafeForNonUnsafePathRejected", func(t *testing.T) {
		var varDecl bytes.Buffer
		varDecl.WriteByte(varTag)
		putVarint(&varDecl, 0)
		putUvarint(&varDecl, 1)

		data := buildRawIExportStream([]rawIExportManifestPkg{
			{path: "example.com/p", name: "p", decls: map[string][]byte{"Injected": varDecl.Bytes()}},
		}, nil)
		imports := map[string]*types.Package{"example.com/p": types.Unsafe}
		_, err := IImportData(token.NewFileSet(), imports, data, "example.com/p")
		requireCausalErr(t, err, `getPackages returned types.Unsafe for "example.com/p"`)
		checkInvariants(t)
	})

	t.Run("ValidUnsafeImportRecordedWithoutMutatingUnsafe", func(t *testing.T) {
		var varDecl bytes.Buffer
		varDecl.WriteByte(varTag)
		putVarint(&varDecl, 0)
		putUvarint(&varDecl, 27) // unsafe.Pointer in predeclared()

		data := buildRawIExportStream([]rawIExportManifestPkg{
			{path: "example.com/p", name: "p", decls: map[string][]byte{"Ptr": varDecl.Bytes()}},
			{path: "unsafe", name: "unsafe"},
		}, nil)
		imports := make(map[string]*types.Package)
		pkg, err := IImportData(token.NewFileSet(), imports, data, "example.com/p")
		if err != nil {
			t.Fatalf("unexpected error importing valid unsafe dependency: %v", err)
		}
		if !slices.Contains(pkg.Imports(), types.Unsafe) {
			t.Fatalf("expected pkg.Imports() to contain types.Unsafe, got %v", pkg.Imports())
		}
		checkInvariants(t)
	})

	t.Run("ImplicitPredeclaredAnyConstraintRejected", func(t *testing.T) {
		var tpDecl bytes.Buffer
		tpDecl.WriteByte(typeParamTag)
		putVarint(&tpDecl, 0)   // NoPos
		putUvarint(&tpDecl, 1)  // implicit = true
		putUvarint(&tpDecl, 31) // predeclared()[31] == any

		data := buildRawIExportStream([]rawIExportManifestPkg{
			{path: "example.com/p", name: "p", decls: map[string][]byte{"F.T": tpDecl.Bytes()}},
		}, nil)
		_, err := IImportData(token.NewFileSet(), make(map[string]*types.Package), data, "example.com/p")
		requireCausalErr(t, err, "predeclared constraint cannot be marked implicit: 31")
		checkInvariants(t)
	})

	t.Run("ImplicitAliasToAnyConstraintRejected", func(t *testing.T) {
		data := buildRawIExportStream([]rawIExportManifestPkg{
			{path: "example.com/p", name: "p"},
		}, func(st *iexportStringTable, declData *bytes.Buffer) map[string]uint64 {
			// 1. Declare type MyAny = any
			aliasOff := uint64(declData.Len())
			declData.WriteByte(aliasTag)
			putVarint(declData, 0)   // NoPos
			putUvarint(declData, 31) // predeclared any

			// 2. Descriptor for aliasType referencing example.com/p.MyAny
			typDescOff := predeclReserved + uint64(declData.Len())
			putUvarint(declData, uint64(aliasType))
			putUvarint(declData, st.off("MyAny"))
			putUvarint(declData, st.off("example.com/p"))

			// 3. typeParamTag with implicit = true referencing typDescOff
			tpOff := uint64(declData.Len())
			declData.WriteByte(typeParamTag)
			putVarint(declData, 0)  // NoPos
			putUvarint(declData, 1) // implicit = true
			putUvarint(declData, typDescOff)

			return map[string]uint64{
				"MyAny": aliasOff,
				"F.T":   tpOff,
			}
		})
		_, err := IImportData(token.NewFileSet(), make(map[string]*types.Package), data, "example.com/p")
		requireCausalErr(t, err, "non-interface constraint marked implicit")
		checkInvariants(t)
	})
}

func buildUnifiedRootStream(rootPkgPath string, injectUnsafeVar bool) []byte {
	pw := pkgbits.NewPkgEncoder(pkgbits.V4, -1)

	var rootPkgIdx pkgbits.Index
	{
		w := pw.NewEncoder(pkgbits.RelocPkg, pkgbits.SyncPkgDef)
		w.String(rootPkgPath)
		if rootPkgPath != "builtin" && rootPkgPath != "unsafe" {
			w.String("p")
		}
		rootPkgIdx = w.Flush()
	}

	var objIndices []pkgbits.Index
	if injectUnsafeVar {
		var unsafePkgIdx pkgbits.Index
		{
			w := pw.NewEncoder(pkgbits.RelocPkg, pkgbits.SyncPkgDef)
			w.String("unsafe")
			unsafePkgIdx = w.Flush()
		}
		var intTypIdx pkgbits.Index
		{
			w := pw.NewEncoder(pkgbits.RelocType, pkgbits.SyncTypeIdx)
			w.Code(pkgbits.TypeBasic)
			w.Len(int(types.Int))
			intTypIdx = w.Flush()
		}
		// RelocName entry 0: non-ObjStub ObjVar targeting package "unsafe"
		{
			w := pw.NewEncoder(pkgbits.RelocName, pkgbits.SyncObject1)
			w.Sync(pkgbits.SyncSym)
			w.Sync(pkgbits.SyncPkg)
			w.Reloc(pkgbits.RelocPkg, unsafePkgIdx)
			w.String("Injected")
			w.Code(pkgbits.ObjVar)
			_ = w.Flush()
		}
		// RelocObjDict entry 0
		{
			w := pw.NewEncoder(pkgbits.RelocObjDict, pkgbits.SyncObject1)
			w.Len(0) // implicits
			w.Len(0) // receivers
			w.Len(0) // explicits
			w.Len(0) // derived
			_ = w.Flush()
		}
		// RelocObj entry 0
		var objIdx pkgbits.Index
		{
			w := pw.NewEncoder(pkgbits.RelocObj, pkgbits.SyncObject1)
			w.Sync(pkgbits.SyncPos)
			w.Bool(false) // NoPos
			w.Sync(pkgbits.SyncType)
			w.Bool(false) // not derived
			w.Reloc(pkgbits.RelocType, intTypIdx)
			objIdx = w.Flush()
		}
		objIndices = append(objIndices, objIdx)
	}

	// PublicRootIdx == 0 in RelocMeta
	{
		w := pw.NewEncoder(pkgbits.RelocMeta, pkgbits.SyncPublic)
		w.Sync(pkgbits.SyncPkg)
		w.Reloc(pkgbits.RelocPkg, rootPkgIdx)
		w.Len(len(objIndices))
		for _, objIdx := range objIndices {
			w.Sync(pkgbits.SyncObject)
			w.Reloc(pkgbits.RelocObj, objIdx)
			w.Len(0)
		}
		w.Sync(pkgbits.SyncEOF)
		if idx := w.Flush(); idx != pkgbits.PublicRootIdx {
			panic("unexpected PublicRootIdx")
		}
	}

	var buf bytes.Buffer
	pw.DumpTo(&buf)
	return buf.Bytes()
}

func TestUImportRejectsPredeclaredMutations(t *testing.T) {
	origUnsafeNames := slices.Clone(types.Unsafe.Scope().Names())
	origUnsafeImports := len(types.Unsafe.Imports())

	checkUnsafeUnchanged := func(t *testing.T) {
		t.Helper()
		if got := types.Unsafe.Scope().Names(); !slices.Equal(got, origUnsafeNames) {
			t.Fatalf("types.Unsafe.Scope().Names() mutated: got %v, want %v", got, origUnsafeNames)
		}
		if got := len(types.Unsafe.Imports()); got != origUnsafeImports {
			t.Fatalf("types.Unsafe.Imports() mutated: got %d, want %d", got, origUnsafeImports)
		}
	}

	t.Run("ValidEmptyRootSucceeds", func(t *testing.T) {
		data := buildUnifiedRootStream("", false)
		_, pkg, err := UImportData(token.NewFileSet(), make(map[string]*types.Package), data, "example.com/valid")
		if err != nil {
			t.Fatalf("unexpected error on valid empty-root unified stream: %v", err)
		}
		if pkg.Path() != "example.com/valid" || pkg.Name() != "p" {
			t.Fatalf("got pkg (%q, %q), want (example.com/valid, p)", pkg.Path(), pkg.Name())
		}
		checkUnsafeUnchanged(t)
	})

	for _, tc := range []struct {
		name            string
		rootPkgInStream string
		importPathArg   string
		injectUnsafeVar bool
		seedImports     map[string]*types.Package
		wantErr         string
	}{
		{
			name:            "ExplicitUnsafeRoot",
			rootPkgInStream: "unsafe",
			importPathArg:   "unsafe",
			wantErr:         `unexpected predeclared package "unsafe"`,
		},
		{
			name:            "EmptyRootWithUnsafeImportPath",
			rootPkgInStream: "",
			importPathArg:   "unsafe",
			wantErr:         `unexpected predeclared package "unsafe"`,
		},
		{
			name:            "MainRootWithBuiltinImportPath",
			rootPkgInStream: "main",
			importPathArg:   "builtin",
			wantErr:         `unexpected predeclared package "builtin"`,
		},
		{
			name:            "BuiltinRoot",
			rootPkgInStream: "builtin",
			importPathArg:   "builtin",
			wantErr:         `unexpected predeclared package "builtin"`,
		},
		{
			name:            "ImportsMapCarriesTypesUnsafeForTarget",
			rootPkgInStream: "example.com/p",
			importPathArg:   "example.com/p",
			seedImports:     map[string]*types.Package{"example.com/p": types.Unsafe},
			wantErr:         `unexpected types.Unsafe in imports map for "example.com/p"`,
		},
		{
			name:            "NonStubObjectInUnsafe",
			rootPkgInStream: "example.com/p",
			importPathArg:   "example.com/p",
			injectUnsafeVar: true,
			wantErr:         `unexpected predeclared package "unsafe"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := buildUnifiedRootStream(tc.rootPkgInStream, tc.injectUnsafeVar)
			imports := make(map[string]*types.Package)
			for k, v := range tc.seedImports {
				imports[k] = v
			}
			_, _, err := UImportData(token.NewFileSet(), imports, data, tc.importPathArg)
			requireCausalErr(t, err, tc.wantErr)
			checkUnsafeUnchanged(t)
		})
	}
}
