package resource

import (
	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/table_info"
	"github.com/jmoiron/sqlx"
	log "github.com/sirupsen/logrus"
	"strings"
	//"github.com/go-playground/validator"
	"fmt"
	"github.com/daptin/daptin/server/conformation"
	"github.com/go-playground/locales/en"
	"github.com/go-playground/universal-translator"
	"gopkg.in/go-playground/validator.v9"
)

type updateOriginalAttributesKey struct{}

type DataValidationMiddleware struct {
	config       *CmsConfig
	tableInfoMap map[string]table_info.TableInfo
	translator   ut.Translator
}

func (dvm DataValidationMiddleware) String() string {
	return "DataValidationMiddleware"
}

func (dvm *DataValidationMiddleware) InterceptAfter(dr *DbResource, req *api2go.Request, results []map[string]interface{}, transaction *sqlx.Tx) ([]map[string]interface{}, error) {

	return results, nil

}

func (dvm *DataValidationMiddleware) InterceptBefore(dr *DbResource, req *api2go.Request, objects []map[string]interface{}, transaction *sqlx.Tx) ([]map[string]interface{}, error) {

	var err error

	switch strings.ToLower(req.PlainRequest.Method) {
	case "get":
		fallthrough
	case "delete":
		break
	case "post":
		fallthrough
	case "patch":
		isCreate := strings.EqualFold(req.PlainRequest.Method, "post")
		table := dvm.tableInfoMap[dr.model.GetName()]
		original, _ := req.PlainRequest.Context().Value(updateOriginalAttributesKey{}).(map[string]interface{})
		var columnTypes map[string]ColumnType
		if ColumnManager != nil {
			columnTypes = ColumnManager.ColumnMap
		}

		//log.Printf("We have %d objects to validate", len(objects))

		for i, obj := range objects {
			for _, columnTag := range table.Conformations {
				colValue, ok := obj[columnTag.ColumnName]
				if !ok {
					continue
				}
				colValueString, ok := colValue.(string)

				if !ok {
					continue
				}
				transformedValue := conformation.TransformString(colValueString, columnTag.Tags)
				objects[i][columnTag.ColumnName] = transformedValue
			}

			for _, column := range table.Columns {
				value, present := obj[column.ColumnName]
				if !present {
					continue
				}
				columnType := strings.ToLower(column.ColumnType)
				definition := columnTypes[columnType]
				switch {
				case columnType == "decimal" || definition.BlueprintType == "number":
					if stored, ok := original[column.ColumnName]; !isCreate && ok && api2go.AreValuesEqual(stored, value) {
						continue
					}
					if err := validateNumericWrite(column, columnType, value, definition.Validations); err != nil {
						return nil, err
					}
				case isRestrictedAssetColumnType(columnType):
					if err := validateAssetColumnValue(columnType, value); err != nil {
						return nil, api2go.NewHTTPError(err, fmt.Sprintf("invalid asset for %s: %v", column.ColumnName, err), 400)
					}
				}
			}
			for _, validate := range table.Validations {

				colValue, ok := obj[validate.ColumnName]
				if !ok {
					if !isCreate || !hasValidationTag(validate.Tags, "required") {
						continue
					}
					colValue = nil
				}
				errs := ValidatorInstance.VarWithValue(colValue, obj, validate.Tags)

				if errs != nil {
					validationErrors, ok := errs.(validator.ValidationErrors)
					if !ok {
						return nil, api2go.NewHTTPError(errs, "failed to validate incoming data", 400)
					}
					httpErr := api2go.NewHTTPError(errs, strings.Replace(validationErrors[0].Translate(dvm.translator), "for ''", fmt.Sprintf("'%v'", validate.ColumnName), 1), 400)
					return nil, httpErr
				}

			}

		}

		break
	default:
		log.Errorf("Invalid method: %v", req.PlainRequest.Method)
	}

	return objects, err

}

func hasValidationTag(tags string, expected string) bool {
	for _, tag := range strings.Split(tags, ",") {
		name := strings.TrimSpace(strings.SplitN(tag, "=", 2)[0])
		if name == expected {
			return true
		}
	}
	return false
}

func NewDataValidationMiddleware(cmsConfig *CmsConfig, cruds *map[string]*DbResource) DatabaseRequestInterceptor {

	tableInfoMap := make(map[string]table_info.TableInfo)

	for _, tabInfo := range cmsConfig.Tables {
		tableInfoMap[tabInfo.TableName] = tabInfo
	}

	e := en.New()
	uni := ut.New(e, e)
	en1, _ := uni.GetTranslator("en") // or fallback if fails to find 'en'

	return &DataValidationMiddleware{
		config:       cmsConfig,
		tableInfoMap: tableInfoMap,
		translator:   en1,
	}
}
