// sailor
// Copyright (C) 2025 SailorHQ and Ashish Shekar (codekidX)

// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.

// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.
package mongostore

import (
	"fmt"
	"reflect"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var timeType = reflect.TypeOf(time.Time{})

// timeCodec stores time.Time as a BSON int64 of nanoseconds since the Unix
// epoch, not the driver's native BSON datetime -- which is also an int64, but
// of *milliseconds*. storetest.Run compares at least one field
// (PublishTarget.Desired.SetAt) by exact instant via time.Time.Equal with no
// truncation tolerance, so millisecond precision loses real information the
// suite depends on. Nanoseconds matches time.Time's own resolution exactly,
// at the cost of giving up the native datetime wire type for every timestamp
// field in this package (so no $-datetime query operators against them --
// see validators.go's epoch proxy, which is a plain int64(0) for the same
// reason).
//
// time.Time{} (the zero value) does not round-trip through UnixNano/time.Unix
// -- it is so far from 1970 that the intermediate nanosecond count overflows
// int64. It is special-cased to the literal int64 0 on both sides, matching
// the same "no legitimate Sailor timestamp is ever exactly the Unix epoch"
// assumption validators.go already relies on for its own epoch proxy.
type timeCodec struct{}

func (timeCodec) EncodeValue(_ bson.EncodeContext, vw bson.ValueWriter, val reflect.Value) error {
	if !val.IsValid() || val.Type() != timeType {
		return fmt.Errorf("timeCodec: cannot encode value of type %s", val.Type())
	}
	t := val.Interface().(time.Time)
	if t.IsZero() {
		return vw.WriteInt64(0)
	}
	return vw.WriteInt64(t.UnixNano())
}

func (timeCodec) DecodeValue(_ bson.DecodeContext, vr bson.ValueReader, val reflect.Value) error {
	if !val.CanSet() || val.Type() != timeType {
		return fmt.Errorf("timeCodec: cannot decode into value of type %s", val.Type())
	}
	if vr.Type() != bson.TypeInt64 {
		return fmt.Errorf("timeCodec: cannot decode BSON type %s into time.Time", vr.Type())
	}
	ns, err := vr.ReadInt64()
	if err != nil {
		return err
	}
	if ns == 0 {
		val.Set(reflect.ValueOf(time.Time{}))
		return nil
	}
	val.Set(reflect.ValueOf(time.Unix(0, ns).UTC()))
	return nil
}

// Registry returns the BSON registry every mongostore connection must use --
// without it, every time.Time field falls back to the driver's lossy
// millisecond-precision native datetime.
func Registry() *bson.Registry {
	reg := bson.NewRegistry()
	reg.RegisterTypeEncoder(timeType, timeCodec{})
	reg.RegisterTypeDecoder(timeType, timeCodec{})
	return reg
}

// ClientOptions returns the *options.ClientOptions every mongostore
// connection -- test harness or production -- must be built from: Registry's
// custom time.Time codec, and DefaultDocumentMap so a map[string]any field's
// nested subdocuments decode as map[string]any, matching what was put in,
// rather than the driver's own default of bson.D for anything typed bare
// any/interface{}. Both are correctness requirements this package's tests
// assume, not tuning -- a connection built any other way will not round-trip
// data the way storetest.Run expects.
func ClientOptions(uri string) *options.ClientOptions {
	return options.Client().
		ApplyURI(uri).
		SetRegistry(Registry()).
		SetBSONOptions(&options.BSONOptions{DefaultDocumentMap: true})
}
