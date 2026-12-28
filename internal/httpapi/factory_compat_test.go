package httpapi

import (
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/model"
)

// legacyFactory 把「只返回 adapter」的旧替身包成迁移 0042 之后的 AdapterFactory
// （工厂还要回传数据源行）。
//
// 回传的行只有 ID，Type 留空：空类型不是 PostgreSQL，鉴权对象走四段
// （querysvc.SQLAuthzObject），与这些用例原本的语义一致。需要 PG 五段的用例
// 自己构造工厂，别用这个助手——它会把 PG 的鉴权对象悄悄降成四段。
func legacyFactory(f func(id int64) (adapter.Adapter, error)) AdapterFactory {
	return func(id int64, _ string) (adapter.Adapter, *model.Datasource, error) {
		ad, err := f(id)
		if err != nil {
			return nil, nil, err
		}
		return ad, &model.Datasource{ID: id}, nil
	}
}
