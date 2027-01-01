package client

import "testing"

// zagoUser giả kiểu riêng của za-go: chỉ đọc được qua ToMap.
type zagoUser struct{ data map[string]any }

func (u *zagoUser) ToMap() map[string]any { return u.data }

// FetchAllFriends trả lát kiểu riêng chứ không phải []any: từng làm danh bạ luôn rỗng.
func TestCollectProfilesReadsTypedSlices(t *testing.T) {
	found := map[string]Profile{}
	collectProfiles([]*zagoUser{
		{data: map[string]any{"userId": "u1", "zaloName": "Lan", "avatar": "https://a/1"}},
		{data: map[string]any{"userId": "u2", "zaloName": "Nam"}},
	}, found, 0)
	if len(found) != 2 || found["u1"].Avatar != "https://a/1" {
		t.Fatalf("thiếu bạn bè: %+v", found)
	}
	collectProfiles([]byte("không phải danh sách hồ sơ"), found, 0)
	if len(found) != 2 {
		t.Fatalf("dữ liệu lạ không được sinh ra hồ sơ: %+v", found)
	}
}

func TestMarkFriendRequestsSeparatesSuggestions(t *testing.T) {
	people := []Profile{
		{UserID: "goi-y", Raw: map[string]any{"recommType": "1", "recommTime": "1798700000000"}},
		{UserID: "moi-cu", Raw: map[string]any{"recommType": "2", "recommTime": "1798600000000"}},
		{UserID: "moi-moi", Raw: map[string]any{"recommType": 2, "recommTime": "1798690000"}},
	}
	markFriendRequests(people)
	want := []struct {
		id, kind string
		at       int64
	}{{"moi-moi", FriendRequestReceived, 1798690000}, {"moi-cu", FriendRequestReceived, 1798600000}, {"goi-y", FriendRequestSuggested, 1798700000}}
	for i, one := range want {
		if people[i].UserID != one.id || people[i].RequestType != one.kind || people[i].RequestedAt != one.at {
			t.Errorf("vị trí %d: muốn %+v, được %+v", i, one, people[i])
		}
	}
}
